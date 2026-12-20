package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yude/anime-renamer/internal/annict"
	"github.com/yude/anime-renamer/internal/artwork"
	"github.com/yude/anime-renamer/internal/cache"
	"github.com/yude/anime-renamer/internal/dateinfer"
	"github.com/yude/anime-renamer/internal/epgstation"
	"github.com/yude/anime-renamer/internal/matcher"
	"github.com/yude/anime-renamer/internal/metadata"
	"github.com/yude/anime-renamer/internal/normalize"
	"github.com/yude/anime-renamer/internal/parser"
	"github.com/yude/anime-renamer/internal/renamer"
	"github.com/yude/anime-renamer/internal/syobocal"
	"github.com/yude/anime-renamer/internal/tsmeta"
)

func main() {
	dryRun := flag.Bool("dry-run", false, "Preview renames without actually renaming")
	recursive := flag.Bool("recursive", false, "Process subdirectories recursively")
	verbose := flag.Bool("verbose", false, "Show detailed output")
	noCache := flag.Bool("no-cache", false, "Disable caching")
	confidenceThreshold := flag.Int("confidence", matcher.AutoRenameThreshold, "Minimum confidence for auto-rename")
	outputDir := flag.String("output", "", "Output directory (default: same as input)")
	groupByWork := flag.Bool("group-by-work", false, "Place each recording in a per-work subdirectory (<dir>/<work>/<file>) instead of moving into renamed/")
	epgstationURL := flag.String("epgstation-url", "", "EPGStation URL for recording-history recovery (or EPGSTATION_URL)")
	tsMetadata := flag.Bool("ts-metadata", true, "Use verified embedded broadcast metadata in .ts/.m2ts recordings")
	metadataMode := flag.String("metadata", "none", "Metadata output: none, auto (embed MP4/MKV, NFO for TS), embedded, or nfo")
	metadataOnly := flag.Bool("metadata-only", false, "Add metadata without renaming or moving videos (defaults to --metadata auto)")
	keepBackup := flag.Bool("keep-backup", false, "Retain successful embedded-metadata recovery backups (default: remove after verified commit)")
	metadataTimeout := flag.Duration("metadata-timeout", metadata.DefaultTimeout, "Maximum time for metadata commands per recording")
	metadataSeason := flag.Int("metadata-season", 1, "Local season number for each independent Annict work; no season is inferred from its title")
	withArtwork := flag.Bool("artwork", false, "Add a title poster and unmodified official thumbnail to each verified work folder")
	artworkOnly := flag.Bool("artwork-only", false, "Add work artwork using existing Annict IDs without renaming or remuxing recordings")
	artworkTimeout := flag.Duration("artwork-timeout", artwork.DefaultTimeout, "Maximum artwork processing time per work folder")
	fontLicense := flag.Bool("artwork-font-license", false, "Display the bundled Japanese font's copyright and license")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "anime-renamer - Annict-based recording file renamer\n\n")
		fmt.Fprintf(os.Stderr, "Usage:\n")
		fmt.Fprintf(os.Stderr, "  anime-renamer [options] <file|directory>\n\n")
		fmt.Fprintf(os.Stderr, "Options:\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  anime-renamer --dry-run \"花ざかりの君たちへ 第2期 ep．7「ずっとそばにいたいから」 (20260813).mp4\"\n")
		fmt.Fprintf(os.Stderr, "  anime-renamer --dry-run --recursive /recordings/\n")
		fmt.Fprintf(os.Stderr, "  anime-renamer /recordings/\n\n")
		fmt.Fprintf(os.Stderr, "Environment:\n")
		fmt.Fprintf(os.Stderr, "  ANNICT_ACCESS_TOKEN    Annict API access token (required)\n")
		fmt.Fprintf(os.Stderr, "  EPGSTATION_URL         Optional EPGStation URL for recording-history recovery\n")
	}
	flag.Parse()
	if *fontLicense {
		fmt.Print(artwork.FontLicense)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := validateTargetArgs(flag.Args()); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		flag.Usage()
		os.Exit(1)
	}
	if err := validateConfidenceThreshold(*confidenceThreshold); err != nil {
		log.Fatal(err)
	}
	if *artworkTimeout <= 0 {
		log.Fatal("--artwork-timeout must be positive")
	}
	if *artworkOnly && (*metadataOnly || *metadataMode != "none" || *outputDir != "") {
		log.Fatal("--artwork-only cannot be combined with --metadata-only, --metadata output, or --output")
	}
	if *groupByWork && (*artworkOnly || *metadataOnly) {
		log.Fatal("--group-by-work cannot be combined with --artwork-only or --metadata-only: recordings stay in place")
	}
	if *withArtwork && !*groupByWork {
		fmt.Fprintln(os.Stderr, "Note: --artwork only adds images to recordings inside their work folder; use --group-by-work to create work folders")
	}
	metadataExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "metadata" {
			metadataExplicit = true
		}
	})
	if *metadataOnly && *metadataMode == "none" {
		if metadataExplicit {
			log.Fatal("--metadata-only cannot be combined with --metadata none")
		}
		*metadataMode = "auto"
	}
	metadataConfig := &metadataOptions{mode: *metadataMode, only: *metadataOnly, season: *metadataSeason, keepBackup: *keepBackup, timeout: *metadataTimeout, ctx: ctx}
	if err := metadataConfig.validate(*outputDir); err != nil {
		log.Fatal(err)
	}

	// Get access token
	token := os.Getenv("ANNICT_ACCESS_TOKEN")
	if token == "" {
		token = loadTokenFromDotenv(flag.Arg(0))
	}
	if token == "" && !*dryRun {
		log.Fatal("ANNICT_ACCESS_TOKEN environment variable is required")
	}

	// Initialize components
	annictClient := annict.NewClient(token).WithContext(ctx)
	if *artworkOnly {
		jobs, err := collectArtworkJobs(flag.Arg(0), *recursive)
		if err != nil {
			log.Fatal(err)
		}
		failures := runArtworkJobs(ctx, jobs, annictClient, *dryRun, *artworkTimeout)
		if ctx.Err() != nil {
			os.Exit(130)
		}
		if code := exitCodeForFailures(failures); code != 0 {
			os.Exit(code)
		}
		return
	}
	syobocalClient := syobocal.NewClient().WithContext(ctx)
	if *epgstationURL == "" {
		*epgstationURL = os.Getenv("EPGSTATION_URL")
	}
	if *epgstationURL == "" {
		*epgstationURL = loadEnvFromDotenv(flag.Arg(0), "EPGSTATION_URL")
	}
	var epgClient epgstationRecordingClient
	if *epgstationURL != "" {
		client, err := epgstation.NewClient(*epgstationURL)
		if err != nil {
			log.Fatal(err)
		}
		epgClient = client.WithContext(ctx)
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = os.Getenv("HOME")
	}
	cacheDir := filepath.Join(homeDir, ".cache", "anime-renamer")
	var c *cache.Cache
	if *noCache {
		c = cache.NewDisabled(cacheDir)
	} else {
		c = cache.New(cacheDir)
	}

	// Collect files to process
	target := flag.Arg(0)
	files, err := collectFiles(target, *recursive)
	if err != nil {
		log.Fatalf("collect files: %v", err)
	}

	if len(files) == 0 {
		log.Fatal("no files found to process")
	}
	files, batchSchedule := prioritizeDateOnlyFiles(files)

	fmt.Fprintf(os.Stderr, "Found %d file(s) to process\n\n", len(files))

	// Process each file
	workCache := make(map[string][]annict.Work)
	episodesCache := make(map[int][]annict.Episode)
	programsCache := make(map[programsCacheKey][]annict.Program)
	plannedDestinations := make(map[string]string)
	processing := &processingContext{syobocalClient: syobocalClient, batchSchedule: batchSchedule, epgstationClient: epgClient}
	if *groupByWork {
		processing.layout = renamer.LayoutWorkDirectory
	}
	if *withArtwork {
		processing.artwork = make(artworkJobs)
	}
	if *metadataMode != "none" {
		processing.metadata = metadataConfig
	}
	if *tsMetadata {
		processing.tsMetadataReader = tsmeta.ReadFile
	}

	organized := 0
	renamed := 0
	previewed := 0
	skipped := 0
	failed := 0
	metadataWritten, metadataPreviewed, metadataUnchanged, metadataPreserved := 0, 0, 0, 0

	for _, file := range files {
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "Interrupted: remaining files were not processed")
			break
		}
		result := processFile(file, annictClient, c, workCache, episodesCache, programsCache, plannedDestinations, *dryRun, *verbose, *confidenceThreshold, *outputDir, processing)
		metadataWritten += result.MetadataWritten
		metadataPreviewed += result.MetadataPreviewed
		metadataUnchanged += result.MetadataUnchanged
		metadataPreserved += result.MetadataPreserved
		if result.Renamed && filepath.Clean(result.OriginalPath) == filepath.Clean(result.NewPath) {
			organized++
		} else if result.Renamed {
			renamed++
		} else if result.Previewed {
			previewed++
		}

		switch {
		case result.Error != nil:
			fmt.Fprintf(os.Stderr, "  ERROR: %v\n\n", result.Error)
			failed++
		case result.SkipReason != "":
			fmt.Fprintf(os.Stderr, "  SKIP: %s\n\n", result.SkipReason)
			skipped++
		case result.Renamed:
		case result.Previewed:
		case result.MetadataWritten+result.MetadataPreviewed+result.MetadataUnchanged+result.MetadataPreserved > 0:
			// Metadata-only successes do not count as renamed recordings.
		default:
			skipped++
		}
	}

	if *withArtwork && ctx.Err() == nil {
		failed += runArtworkJobs(ctx, processing.artwork, annictClient, *dryRun, *artworkTimeout)
	}
	// Summary
	fmt.Fprintf(os.Stderr, "\n--- Summary ---\n")
	if *dryRun {
		fmt.Fprintf(os.Stderr, "Dry-run mode: no recordings or metadata files were changed\n")
		fmt.Fprintf(os.Stderr, "Would rename: %d\n", previewed)
		fmt.Fprintf(os.Stderr, "Already organized: %d\n", organized)
	} else {
		fmt.Fprintf(os.Stderr, "Renamed: %d\nAlready organized: %d\n", renamed, organized)
	}
	fmt.Fprintf(os.Stderr, "Skipped: %d\n", skipped)
	fmt.Fprintf(os.Stderr, "Failed:  %d\n", failed)
	if *metadataMode != "none" {
		fmt.Fprintf(os.Stderr, "Metadata: written=%d would-write=%d unchanged=%d preserved-existing=%d\n", metadataWritten, metadataPreviewed, metadataUnchanged, metadataPreserved)
	}
	if ctx.Err() != nil {
		os.Exit(130)
	}
	if code := exitCodeForFailures(failed); code != 0 {
		os.Exit(code)
	}
}

func exitCodeForFailures(failed int) int {
	if failed > 0 {
		return 1
	}
	return 0
}

type syobocalProgramClient interface {
	GetPrograms(tid int, date time.Time) ([]syobocal.Program, error)
}

type processingContext struct {
	syobocalClient   syobocalProgramClient
	batchSchedule    *batchScheduleContext
	epgstationClient epgstationRecordingClient
	syobocalChannels []syobocal.Channel
	tsMetadataReader func(string) (*tsmeta.Broadcast, error)
	metadata         *metadataOptions
	artwork          artworkJobs
	// layout selects the flat renamed/ directory (default) or per-work directories.
	layout renamer.Layout
}

type channelAnchorState struct {
	channelID int
	keys      map[string]bool
	conflict  bool
}

type batchScheduleContext struct {
	targetTitles map[string]bool
	anchors      map[int]*channelAnchorState
}

func newBatchScheduleContext() *batchScheduleContext {
	return &batchScheduleContext{
		targetTitles: make(map[string]bool),
		anchors:      make(map[int]*channelAnchorState),
	}
}

func (b *batchScheduleContext) wantsAnchors(titles ...string) bool {
	if b == nil {
		return false
	}
	for _, title := range titles {
		if b.targetTitles[normalize.NormalizeTitleForMatch(title)] {
			return true
		}
	}
	return false
}

func (b *batchScheduleContext) record(workID, channelID int, key string) {
	if b == nil || workID <= 0 || channelID <= 0 || key == "" {
		return
	}
	state := b.anchors[workID]
	if state == nil {
		state = &channelAnchorState{channelID: channelID, keys: make(map[string]bool)}
		b.anchors[workID] = state
	}
	if state.conflict || state.keys[key] {
		return
	}
	if state.channelID != channelID {
		state.conflict = true
		return
	}
	state.keys[key] = true
}

func (b *batchScheduleContext) trustedChannel(workID int) (channelID, anchors int, ok bool) {
	if b == nil {
		return 0, 0, false
	}
	state := b.anchors[workID]
	if state == nil || state.conflict || len(state.keys) < 2 {
		return 0, 0, false
	}
	return state.channelID, len(state.keys), true
}

func processFile(
	file string,
	client *annict.Client,
	c *cache.Cache,
	workCache map[string][]annict.Work,
	episodesCache map[int][]annict.Episode,
	programsCache map[programsCacheKey][]annict.Program,
	plannedDestinations map[string]string,
	dryRun, verbose bool,
	confidenceThreshold int,
	outputDir string,
	contexts ...*processingContext,
) *renamer.RenameResult {
	var runtime *processingContext
	if len(contexts) > 0 {
		runtime = contexts[0]
	}
	baseName := filepath.Base(file)
	fmt.Fprintf(os.Stderr, "Processing: %s\n", baseName)

	// Step 1: Parse filename
	meta, err := parser.ParseFilename(baseName)
	if err != nil {
		if errors.Is(err, parser.ErrNoMeaningfulContent) {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("no meaningful work title or episode in %q", baseName),
			}
		}
		if errors.Is(err, parser.ErrAmbiguousEpisode) || errors.Is(err, parser.ErrUnsupportedEpisode) {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("cannot represent as one supported episode: %v", err),
			}
		}
		return &renamer.RenameResult{
			OriginalPath: file,
			Error:        fmt.Errorf("parse filename: %w", err),
		}
	}

	fmt.Fprintf(os.Stderr, "  Parsed:    Work=%q Episode=%s Subtitle=%q Date=%s\n",
		meta.WorkTitle, matcher.MetadataEpisodeLabel(meta), meta.Subtitle,
		meta.RecordedDate.Format("2006-01-02"))
	if corrected, ok := matcher.CorrectMetadataSubtitle(meta); ok {
		meta = corrected
		fmt.Fprintf(os.Stderr, "  Fallback:  verified work/episode-specific subtitle spelling: %q\n", meta.Subtitle)
	}
	var embedded *embeddedRecording
	if runtime != nil && runtime.tsMetadataReader != nil && isTransportStream(file) {
		broadcast, readErr := runtime.tsMetadataReader(file)
		if errors.Is(readErr, tsmeta.ErrAmbiguous) {
			return &renamer.RenameResult{OriginalPath: file, SkipReason: readErr.Error()}
		}
		if readErr != nil && !errors.Is(readErr, tsmeta.ErrUnavailable) {
			return &renamer.RenameResult{OriginalPath: file, Error: fmt.Errorf("read TS metadata: %w", readErr)}
		}
		if readErr == nil && broadcast != nil {
			fileMeta, parseErr := parser.ParseBroadcastFilename(baseName)
			if parseErr != nil {
				return &renamer.RenameResult{OriginalPath: file, SkipReason: fmt.Sprintf("TS filename could not be verified: %v", parseErr)}
			}
			if corrected, ok := matcher.CorrectMetadataSubtitle(fileMeta); ok {
				fileMeta = corrected
			}
			meta = fileMeta
			meta, embedded, err = mergeEmbeddedRecording(meta, broadcast)
			if err != nil {
				return &renamer.RenameResult{OriginalPath: file, SkipReason: fmt.Sprintf("TS EPG conflicts with the filename: %v", err)}
			}
			fmt.Fprintf(os.Stderr, "  TS EPG:    Work=%q Episode=%s Subtitle=%q Channel=%q Start=%s\n", meta.WorkTitle, matcher.MetadataEpisodeLabel(meta), meta.Subtitle, broadcast.Channel, broadcast.StartedAt.Format(time.RFC3339))
		} else if verbose {
			fmt.Fprintf(os.Stderr, "  TS EPG:    unavailable (%v); using existing filename/history checks\n", readErr)
		}
	}
	if standaloneCandidate(meta) {
		return processStandaloneRecording(file, meta, client, c, workCache, episodesCache, plannedDestinations, dryRun, confidenceThreshold, outputDir, runtime)
	}
	if mapped, ok := mapVerifiedSelectionEpisode(meta); ok {
		meta = mapped
		fmt.Fprintf(os.Stderr, "  Fallback:  verified selection schedule maps to Work=%q Episode=%d Subtitle=%q\n",
			meta.WorkTitle, meta.EpisodeNumber, meta.Subtitle)
	}
	numberlessRecovery := meta.EpisodeNumber <= 0 && meta.EpisodeLabel == ""
	dateOnlyRecovery := isDateOnlyRecoveryCandidate(meta)
	dateBackedRecovery := isDateBackedRecoveryCandidate(meta)
	if meta.EpisodeNumber <= 0 && meta.EpisodeLabel == "" && meta.Subtitle == "" && !meta.FinalEpisode && !dateOnlyRecovery {
		return &renamer.RenameResult{
			OriginalPath: file,
			SkipReason:   fmt.Sprintf("no supported single episode number, subtitle, or final-episode marker found in %q", baseName),
		}
	}

	// Step 2: Search Annict for work
	works, err := searchWork(client, c, meta.WorkTitle, workCache, episodesCache)
	if err != nil {
		return &renamer.RenameResult{
			OriginalPath: file,
			Error:        fmt.Errorf("search work: %w", err),
		}
	}
	if len(works) == 0 {
		if hint, ok := directoryTitleHint(file, meta.WorkTitle); ok {
			works, err = searchWork(client, c, hint, workCache, episodesCache)
			if err != nil {
				return &renamer.RenameResult{
					OriginalPath: file,
					Error:        fmt.Errorf("search work using directory title %q: %w", hint, err),
				}
			}
			if len(works) > 0 {
				metadataWithHint := *meta
				metadataWithHint.WorkTitle = hint
				meta = &metadataWithHint
				fmt.Fprintf(os.Stderr, "  Fallback:  using parent directory as work title: %q\n", hint)
			}
		}
	}

	if len(works) == 0 {
		if numberlessRecovery || meta.EpisodeLabel != "" {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("numberless episode could not identify an Annict work for %q", meta.WorkTitle),
			}
		}
		return &renamer.RenameResult{
			OriginalPath: file,
			Error:        fmt.Errorf("no works found for %q", meta.WorkTitle),
		}
	}

	fmt.Fprintf(os.Stderr, "  Annict:    %d work candidate(s): %s\n", len(works), workTitles(works))

	// Work entries cached before Syobocal support do not contain a TID. Refresh
	// only date-only candidates and numbered files that can serve as batch
	// anchors, leaving unrelated numbered paths on their existing cache flow.
	needsAnchorMetadata := runtime != nil && runtime.batchSchedule != nil && runtime.batchSchedule.wantsAnchors(meta.WorkTitle, works[0].Title)
	needsEmbeddedSchedule := embedded != nil && ((embedded.metadata.EpisodeNumber <= 0 && embedded.metadata.EpisodeLabel == "") || embedded.metadata.Subtitle == "")
	if (dateBackedRecovery || needsAnchorMetadata || needsEmbeddedSchedule) && len(works) == 1 && works[0].SyobocalTID == "" {
		originalWork := works[0]
		refreshed, refreshErr := refreshWorkMetadata(client, c, meta.WorkTitle, workCache, episodesCache)
		if refreshErr != nil && dateOnlyRecovery {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("date-only episode could not refresh Annict metadata: %v", refreshErr),
			}
		}
		if refreshErr == nil && len(refreshed) == 1 && refreshed[0].ID == originalWork.ID {
			works = refreshed
		}
		if dateOnlyRecovery && (len(refreshed) != 1 || refreshed[0].ID != originalWork.ID) {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("date-only episode could not uniquely refresh Annict work %q", meta.WorkTitle),
			}
		}
	}

	// Step 3: Get episodes for each candidate work
	for _, w := range works {
		if _, ok := episodesCache[w.ID]; !ok {
			episodes, err := getEpisodes(client, c, w.ID, episodesCache)
			if err != nil {
				return &renamer.RenameResult{OriginalPath: file, Error: fmt.Errorf("cannot verify all work candidates; episodes for %q: %w", w.Title, err)}
			}
			episodesCache[w.ID] = episodes
			fmt.Fprintf(os.Stderr, "  Episodes: %d for %q\n", len(episodes), w.Title)
		}
	}

	// Step 4: Match work and episode before fetching date-sensitive program
	// data. Programs only verify the already-selected episode; they do not
	// participate in work disambiguation, so fetching them for every work
	// candidate wastes one API request per rejected candidate.
	var result *matcher.MatchResult
	if meta.EpisodeLabel != "" {
		result = matcher.Match(meta, works, episodesCache, nil)
		if result == nil && embedded != nil {
			if specialResult, specialErr := matchEmbeddedFractionalSpecial(meta, embedded, works, episodesCache, c, runtime); specialErr == nil {
				result = specialResult
			}
		}
		if result == nil {
			return &renamer.RenameResult{OriginalPath: file, SkipReason: fmt.Sprintf("fractional episode %s could not be uniquely verified against Annict", meta.EpisodeLabel)}
		}
	} else if dateOnlyRecovery {
		var scheduleClient syobocalProgramClient
		var batchSchedule *batchScheduleContext
		if runtime != nil {
			scheduleClient = runtime.syobocalClient
			batchSchedule = runtime.batchSchedule
		}
		if embedded != nil {
			result, err = matchEmbeddedSchedule(meta, embedded, works, episodesCache, c, runtime)
		} else {
			result, err = matchDateOnly(meta, works, episodesCache, c, scheduleClient, batchSchedule)
		}
		if err != nil && len(works) == 1 {
			relatedWorks, relatedErr := searchRelatedWorks(client, c, meta.WorkTitle, workCache, episodesCache)
			if relatedErr == nil && len(relatedWorks) > len(works) {
				if relatedResult, relatedDateErr := matchDateOnlyAcrossWorks(meta, relatedWorks, episodesCache, c, scheduleClient, batchSchedule); relatedDateErr == nil {
					result = relatedResult
					err = nil
					fmt.Fprintf(os.Stderr, "  Fallback:  date uniquely identified an explicitly named related work\n")
				} else {
					err = fmt.Errorf("%v; related works: %w", err, relatedDateErr)
				}
			} else if relatedErr != nil {
				err = fmt.Errorf("%v; search related works: %w", err, relatedErr)
			}
		}
		if err != nil && runtime != nil && runtime.epgstationClient != nil {
			if epgResult, epgErr := matchEPGStationRecording(baseName, meta, client, c, workCache, episodesCache, runtime); epgErr == nil {
				result, err = epgResult, nil
				fmt.Fprintf(os.Stderr, "  Fallback:  EPGStation recording history verified the source channel and broadcast time\n")
			} else {
				err = fmt.Errorf("%v; EPGStation: %w", err, epgErr)
			}
		}
		if err != nil {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("date-only episode could not be verified: %v", err),
			}
		}
	} else if meta.FinalEpisode && meta.EpisodeNumber == 0 && meta.Subtitle == "" && !meta.RecordedDate.IsZero() && len(works) == 1 {
		var scheduleClient syobocalProgramClient
		var batchSchedule *batchScheduleContext
		if runtime != nil {
			scheduleClient = runtime.syobocalClient
			batchSchedule = runtime.batchSchedule
		}
		relatedWorks, relatedErr := searchRelatedWorks(client, c, meta.WorkTitle, workCache, episodesCache)
		if relatedErr != nil {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("dated final episode could not search related works: %v", relatedErr),
			}
		}
		if len(relatedWorks) > len(works) {
			result, err = matchDateOnlyAcrossWorks(meta, relatedWorks, episodesCache, c, scheduleClient, batchSchedule)
			if err != nil {
				return &renamer.RenameResult{
					OriginalPath: file,
					SkipReason:   fmt.Sprintf("dated final episode could not be verified across related works: %v", err),
				}
			}
			fmt.Fprintf(os.Stderr, "  Fallback:  date selected the final episode of an explicitly named related work\n")
		} else {
			result = matcher.Match(meta, works, episodesCache, nil)
		}
	} else {
		result = matcher.Match(meta, works, episodesCache, nil)
		if meta.EpisodeNumber > 0 && meta.Subtitle == "" && !meta.RecordedDate.IsZero() && len(works) > 1 &&
			(result == nil || result.Episode == nil || result.Confidence < matcher.AutoRenameThreshold) {
			var scheduleClient syobocalProgramClient
			if runtime != nil {
				scheduleClient = runtime.syobocalClient
			}
			if dateResult, dateErr := matchNumberedDateAcrossWorks(meta, works, episodesCache, c, scheduleClient); dateErr == nil {
				result = dateResult
				fmt.Fprintf(os.Stderr, "  Fallback:  date and episode number uniquely identified an Annict work\n")
			} else if result != nil {
				result.Reasons = append(result.Reasons, fmt.Sprintf("numbered date disambiguation failed: %v", dateErr))
			}
		}
		if dateBackedRecovery && (result == nil || result.Episode == nil || result.Confidence < matcher.AutoRenameThreshold) {
			var scheduleClient syobocalProgramClient
			var batchSchedule *batchScheduleContext
			if runtime != nil {
				scheduleClient = runtime.syobocalClient
				batchSchedule = runtime.batchSchedule
			}
			if dateResult, dateErr := matchDateOnly(meta, works, episodesCache, c, scheduleClient, batchSchedule); dateErr == nil {
				result = dateResult
			} else if result != nil {
				if len(works) == 1 {
					relatedWorks, relatedErr := searchRelatedWorks(client, c, meta.WorkTitle, workCache, episodesCache)
					if relatedErr == nil {
						if relatedResult, relatedDateErr := matchDateBackedRelated(meta, relatedWorks, episodesCache, c, scheduleClient); relatedDateErr == nil {
							result = relatedResult
							dateErr = nil
						} else {
							dateErr = fmt.Errorf("%v; related works: %w", dateErr, relatedDateErr)
						}
					} else {
						dateErr = fmt.Errorf("%v; search related works: %w", dateErr, relatedErr)
					}
				}
				if dateErr != nil {
					result.Reasons = append(result.Reasons, fmt.Sprintf("date-backed subtitle recovery failed: %v", dateErr))
				}
			}
		}
	}
	if result == nil {
		if numberlessRecovery {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("numberless episode did not uniquely match %q", meta.WorkTitle),
			}
		}
		return &renamer.RenameResult{
			OriginalPath: file,
			Error:        fmt.Errorf("no match found for %q", meta.WorkTitle),
		}
	}
	usedRelatedWorks := false
	// An older work can share the exact base title and episode numbers with a
	// newer, explicitly labelled continuation or remake. If the selected
	// episode contradicts the file subtitle, give those related works a chance
	// to provide a stronger match instead of stopping at the first number.
	shouldRetryRelated := !dateOnlyRecovery && ((meta.EpisodeNumber > 0 && result.Episode == nil) || (meta.Subtitle != "" && result.Confidence < matcher.AutoRenameThreshold))
	if shouldRetryRelated {
		relatedWorks, relatedErr := searchRelatedWorks(client, c, meta.WorkTitle, workCache, episodesCache)
		if relatedErr != nil {
			return &renamer.RenameResult{OriginalPath: file, Error: fmt.Errorf("related candidates could not be completely verified: %w", relatedErr)}
		} else if relatedResult := matcher.MatchRelated(meta, relatedWorks, episodesCache, nil); relatedResult != nil && relatedResult.Episode != nil && (result.Episode == nil || relatedResult.Confidence > result.Confidence) {
			works = relatedWorks
			result = relatedResult
			usedRelatedWorks = true
			fmt.Fprintf(os.Stderr, "  Fallback:  found a stronger match in an explicitly named related work\n")
		}
	}
	if meta.Subtitle != "" && result.Episode == nil {
		specialWorks, specialErr := searchSpecialWorks(client, c, meta.WorkTitle, workCache, episodesCache)
		if specialErr != nil {
			return &renamer.RenameResult{OriginalPath: file, Error: fmt.Errorf("special candidates could not be completely verified: %w", specialErr)}
		} else if specialResult := matcher.Match(meta, specialWorks, episodesCache, nil); specialResult != nil && specialResult.Episode != nil && specialResult.Confidence > result.Confidence {
			works = specialWorks
			result = specialResult
			usedRelatedWorks = false
			fmt.Fprintf(os.Stderr, "  Fallback:  exact subtitle matched an explicitly labelled special work\n")
		}
	}

	// Step 5: Fetch programs only when date verification can change the
	// threshold decision, or when verbose output explicitly requests program
	// details. Programs do not alter the selected work or episode, so a normal
	// exact match that already meets the threshold needs no extra API round
	// trip. The in-memory cache remains keyed by work and recording date.
	needsProgram := !dateOnlyRecovery && (verbose || result.Confidence < confidenceThreshold)
	if needsProgram && result.Work != nil && result.Episode != nil && !meta.RecordedDate.IsZero() {
		programs, err := getPrograms(client, result.Work.ID, meta.RecordedDate, programsCache)
		if err != nil {
			if verbose {
				fmt.Fprintf(os.Stderr, "  Warning: could not get programs for %s: %v\n", result.Work.Title, err)
			}
		} else {
			if verbose {
				fmt.Fprintf(os.Stderr, "  Programs: %d for %q\n", len(programs), result.Work.Title)
			}
			if len(programs) > 0 {
				programsByWork := map[int][]annict.Program{result.Work.ID: programs}
				if usedRelatedWorks {
					result = matcher.MatchRelated(meta, works, episodesCache, programsByWork)
				} else {
					result = matcher.Match(meta, works, episodesCache, programsByWork)
				}
			}
		}
	}

	if embedded != nil {
		if err := verifyEmbeddedMatch(meta, embedded, result, works, episodesCache, c, runtime); err != nil {
			return &renamer.RenameResult{OriginalPath: file, SkipReason: fmt.Sprintf("TS EPG could not corroborate the Annict match: %v", err)}
		}
		result.Reasons = append(result.Reasons, "embedded present EIT, broadcast clock, PAT/PMT and SDT identified the recorded programme")
	}

	// Always show match result (even without --verbose)
	fmt.Fprintf(os.Stderr, "  Match:     confidence=%d threshold=%d\n", result.Confidence, confidenceThreshold)
	for _, reason := range result.Reasons {
		fmt.Fprintf(os.Stderr, "    - %s\n", reason)
	}

	if verbose && result.Work != nil {
		fmt.Fprintf(os.Stderr, "  Annict detail:\n")
		fmt.Fprintf(os.Stderr, "    Work:      %s (ID: %d, season: %s)\n", result.Work.Title, result.Work.ID, result.Work.SeasonName)
		if result.Episode != nil {
			epLabel, _ := matcher.MatchResultEpisodeLabel(result)
			fmt.Fprintf(os.Stderr, "    Episode:   %s - %s (ID: %d)\n", epLabel, result.Episode.Title, result.Episode.ID)
		}
		if result.Program != nil {
			fmt.Fprintf(os.Stderr, "    Program:   %s (rebroadcast: %v, channel: %s)\n",
				result.Program.StartedAt.Format("2006-01-02 15:04"),
				result.Program.IsRebroadcast,
				result.Program.Channel.Name)
		}
	}

	// Step 6: Check confidence
	if result.Confidence < confidenceThreshold {
		if numberlessRecovery {
			return &renamer.RenameResult{
				OriginalPath: file,
				SkipReason:   fmt.Sprintf("numberless episode confidence %d below threshold %d", result.Confidence, confidenceThreshold),
			}
		}
		return &renamer.RenameResult{
			OriginalPath: file,
			Error:        fmt.Errorf("confidence %d below threshold %d", result.Confidence, confidenceThreshold),
		}
	}

	// Numbered recordings in the same batch can fingerprint a broadcast
	// channel for later date-only files. Failure to establish an anchor never
	// changes the already-safe numbered result.
	if runtime != nil && runtime.batchSchedule != nil && runtime.syobocalClient != nil &&
		meta.EpisodeNumber > 0 && !meta.RecordedDate.IsZero() && result.Work != nil && result.Episode != nil &&
		runtime.batchSchedule.wantsAnchors(meta.WorkTitle, result.Work.Title) {
		if anchorReason, anchorErr := observeScheduleAnchor(meta, result, c, runtime.syobocalClient, runtime.batchSchedule); verbose {
			if anchorErr != nil {
				fmt.Fprintf(os.Stderr, "  Schedule anchor skipped: %v\n", anchorErr)
			} else {
				fmt.Fprintf(os.Stderr, "  Schedule anchor: %s\n", anchorReason)
			}
		}
	}

	// Step 7: Rename (or preview in dry-run mode). Existing filesystem entries
	// and earlier batch reservations are preserved under duplicate/ with a
	// one-based suffix instead of being overwritten or dropped.
	return renameMatchedRecording(file, result, dryRun, outputDir, plannedDestinations, runtime)
}

func renameMatchedRecording(file string, result *matcher.MatchResult, dryRun bool, outputDir string, plannedDestinations map[string]string, contexts ...*processingContext) *renamer.RenameResult {
	var renamed *renamer.RenameResult
	layout := renamer.LayoutFlat
	if len(contexts) > 0 && contexts[0] != nil {
		layout = contexts[0].layout
	}
	if len(contexts) > 0 && contexts[0] != nil && contexts[0].metadata != nil {
		renamed = processMatchedMetadata(file, result, dryRun, outputDir, plannedDestinations, layout, contexts[0].metadata)
	} else {
		renamed = renameWithoutMetadata(file, result, dryRun, outputDir, plannedDestinations, layout)
	}
	if renamed.Error == nil && renamed.SkipReason == "" && len(contexts) > 0 && contexts[0] != nil && contexts[0].artwork != nil {
		contexts[0].artwork.matched(renamed.NewPath, result)
	}
	return renamed
}

func renameWithoutMetadata(file string, result *matcher.MatchResult, dryRun bool, outputDir string, plannedDestinations map[string]string, layout renamer.Layout) *renamer.RenameResult {
	result2 := renamer.RenameWithReservations(file, result, dryRun, outputDir, layout, plannedDestinations)
	if result2.Error != nil {
		return result2
	}
	plannedDestinations[filepath.Clean(result2.NewPath)] = file

	displayPath := filepath.Base(result2.NewPath)
	if filepath.Base(filepath.Dir(result2.NewPath)) == "duplicate" {
		displayPath = filepath.Join("duplicate", displayPath)
	}
	fmt.Fprintf(os.Stderr, "  Rename:    %s\n", displayPath)
	return result2
}

func isDateOnlyRecoveryCandidate(meta *parser.RecordingMetadata) bool {
	return isDateBackedRecoveryCandidate(meta) && meta.Subtitle == ""
}

func isDateBackedRecoveryCandidate(meta *parser.RecordingMetadata) bool {
	if meta == nil || meta.EpisodeNumber > 0 || meta.EpisodeLabel != "" || meta.FinalEpisode || meta.RecordedDate.IsZero() {
		return false
	}
	title := normalize.Normalize(meta.WorkTitle)
	for _, marker := range []string{"総集編", "特別編", "特番", "スペシャル", "一挙放送", "セレクション", "劇場版", "映画", "金曜ロードショー"} {
		if strings.Contains(title, marker) {
			return false
		}
	}
	return true
}

// prioritizeDateOnlyFiles keeps each group stable but places explicit
// episode identities first. That guarantees channel anchors are available to
// every date-only candidate and gives explicit recordings first claim on a
// duplicate destination. Subtitle-bearing recovery candidates do not request
// anchors: doing so would add schedule lookups for every numbered recording
// in the same work merely to support one fallback.
func prioritizeDateOnlyFiles(files []string) ([]string, *batchScheduleContext) {
	batch := newBatchScheduleContext()
	dateOnly := make([]bool, len(files))
	for i, file := range files {
		meta, err := parser.ParseFilename(filepath.Base(file))
		if err != nil || !isDateOnlyRecoveryCandidate(meta) {
			continue
		}
		dateOnly[i] = true
		batch.targetTitles[normalize.NormalizeTitleForMatch(meta.WorkTitle)] = true
	}

	ordered := make([]string, 0, len(files))
	for i, file := range files {
		if !dateOnly[i] {
			ordered = append(ordered, file)
		}
	}
	for i, file := range files {
		if dateOnly[i] {
			ordered = append(ordered, file)
		}
	}
	return ordered, batch
}

func directoryTitleHint(file, parsedTitle string) (string, bool) {
	dir := filepath.Clean(filepath.Dir(file))
	hint := filepath.Base(dir)
	if hint == "" || hint == "." || hint == string(filepath.Separator) || hint == renamer.RenamedDirectory || hint == "duplicate" {
		return "", false
	}
	if normalize.NormalizeForSearch(hint) == normalize.NormalizeForSearch(parsedTitle) {
		return "", false
	}
	return hint, true
}

func workTitles(works []annict.Work) string {
	titles := make([]string, len(works))
	for i, w := range works {
		titles[i] = fmt.Sprintf("%q", w.Title)
	}
	return strings.Join(titles, ", ")
}

func refreshWorkMetadata(client *annict.Client, c *cache.Cache, title string, wc map[string][]annict.Work, ec map[int][]annict.Episode) ([]annict.Work, error) {
	works, episodesByWork, err := client.SearchWorks(title)
	if err != nil {
		return nil, err
	}
	works = matcher.MatchingWorks(title, works)
	wc[title] = works
	if len(works) == 1 {
		_ = c.SetWork(title, &works[0])
	}
	for _, work := range works {
		episodes, ok := episodesByWork[work.ID]
		if !ok || !episodesComplete(work, episodes) {
			continue
		}
		ec[work.ID] = episodes
		_ = c.SetEpisodes(work.ID, episodes)
	}
	return works, nil
}

func matchDateOnly(meta *parser.RecordingMetadata, works []annict.Work, episodesByWork map[int][]annict.Episode, c *cache.Cache, client syobocalProgramClient, batch *batchScheduleContext) (*matcher.MatchResult, error) {
	if len(works) != 1 {
		return nil, fmt.Errorf("annict work is ambiguous (%d candidates)", len(works))
	}
	work := works[0]
	tid, err := strconv.Atoi(work.SyobocalTID)
	if err != nil || tid <= 0 {
		return nil, fmt.Errorf("annict work %q has no valid Syobocal TID", work.Title)
	}
	if client == nil {
		return nil, fmt.Errorf("syobocal client is unavailable")
	}

	programs, err := getSyobocalPrograms(c, client, tid, meta.RecordedDate)
	if err != nil {
		return nil, err
	}

	episode, reason := dateinfer.ResolveUniqueWithSubtitle(meta.RecordedDate, episodesByWork[work.ID], programs, meta.Subtitle)
	if episode == nil {
		if channelID, anchors, ok := batch.trustedChannel(work.ID); ok {
			if channelEpisode, channelReason := dateinfer.ResolveForChannelWithSubtitle(meta.RecordedDate, episodesByWork[work.ID], programs, channelID, meta.Subtitle); channelEpisode != nil {
				episode = channelEpisode
				reason = fmt.Sprintf("%s using %d consistent batch anchors", channelReason, anchors)
			} else {
				reason = fmt.Sprintf("%s; trusted channel also failed: %s", reason, channelReason)
			}
		}
	}
	if episode == nil {
		if warnedEpisode, warnedReason := dateinfer.ResolveCorroboratedWarnedWithSubtitle(meta.RecordedDate, episodesByWork[work.ID], programs, meta.Subtitle); warnedEpisode != nil {
			episode = warnedEpisode
			reason = warnedReason
		} else {
			reason = fmt.Sprintf("%s; corroborated warning-only schedule also failed: %s", reason, warnedReason)
		}
	}
	if episode == nil {
		return nil, errors.New(reason)
	}
	return &matcher.MatchResult{
		Work:       &work,
		Episode:    episode,
		Confidence: matcher.AutoRenameThreshold,
		Reasons: []string{
			"work title uniquely matched Annict",
			reason,
		},
	}, nil
}

func matchDateOnlyAcrossWorks(meta *parser.RecordingMetadata, works []annict.Work, episodesByWork map[int][]annict.Episode, c *cache.Cache, client syobocalProgramClient, batch *batchScheduleContext) (*matcher.MatchResult, error) {
	if len(works) == 0 {
		return nil, errors.New("no related Annict works")
	}
	if len(works) == 1 {
		return matchDateOnly(meta, works, episodesByWork, c, client, batch)
	}
	if client == nil {
		return nil, errors.New("syobocal client is unavailable")
	}

	type resolvedWork struct {
		work    annict.Work
		episode *annict.Episode
		reason  string
	}
	resolved := make([]resolvedWork, 0, 1)
	var unresolved []string
	for _, work := range works {
		tid, err := strconv.Atoi(work.SyobocalTID)
		if err != nil || tid <= 0 {
			unresolved = append(unresolved, fmt.Sprintf("%q has no valid Syobocal TID", work.Title))
			continue
		}
		programs, err := getSyobocalPrograms(c, client, tid, meta.RecordedDate)
		if err != nil {
			unresolved = append(unresolved, fmt.Sprintf("%q schedule lookup failed: %v", work.Title, err))
			continue
		}
		episode, reason := dateinfer.ResolveUniqueWithSubtitle(meta.RecordedDate, episodesByWork[work.ID], programs, meta.Subtitle)
		if episode == nil {
			if channelID, anchors, ok := batch.trustedChannel(work.ID); ok {
				if channelEpisode, channelReason := dateinfer.ResolveForChannelWithSubtitle(meta.RecordedDate, episodesByWork[work.ID], programs, channelID, meta.Subtitle); channelEpisode != nil {
					episode = channelEpisode
					reason = fmt.Sprintf("%s using %d consistent batch anchors", channelReason, anchors)
				} else {
					reason = fmt.Sprintf("%s; trusted channel also failed: %s", reason, channelReason)
				}
			}
		}
		if episode == nil {
			if warnedEpisode, warnedReason := dateinfer.ResolveCorroboratedWarnedWithSubtitle(meta.RecordedDate, episodesByWork[work.ID], programs, meta.Subtitle); warnedEpisode != nil {
				episode = warnedEpisode
				reason = warnedReason
			} else {
				reason = fmt.Sprintf("%s; corroborated warning-only schedule also failed: %s", reason, warnedReason)
			}
		}
		if episode == nil {
			if dateinfer.HasUsableSchedule(meta.RecordedDate, programs) {
				unresolved = append(unresolved, fmt.Sprintf("%q: %s", work.Title, reason))
			}
			continue
		}
		resolved = append(resolved, resolvedWork{work: work, episode: episode, reason: reason})
	}
	if len(unresolved) > 0 {
		if result, err := matchSharedCourSchedule(meta, works, episodesByWork, c, client); err == nil {
			return result, nil
		}
		return nil, fmt.Errorf("related work candidates remain unverified: %s", strings.Join(unresolved, "; "))
	}
	if len(resolved) != 1 {
		return nil, fmt.Errorf("date resolved %d related works", len(resolved))
	}
	match := resolved[0]
	return &matcher.MatchResult{
		Work:       &match.work,
		Episode:    match.episode,
		Confidence: matcher.AutoRenameThreshold,
		Reasons: []string{
			"related work title and date uniquely matched",
			match.reason,
		},
	}, nil
}

func matchNumberedDateAcrossWorks(meta *parser.RecordingMetadata, works []annict.Work, episodesByWork map[int][]annict.Episode, c *cache.Cache, client syobocalProgramClient) (*matcher.MatchResult, error) {
	if meta.EpisodeNumber <= 0 || meta.RecordedDate.IsZero() {
		return nil, errors.New("episode number or recording date is missing")
	}
	if len(works) < 2 {
		return nil, errors.New("multiple Annict work candidates are required")
	}
	if client == nil {
		return nil, errors.New("syobocal client is unavailable")
	}

	type resolvedWork struct {
		work    annict.Work
		episode *annict.Episode
		reason  string
	}
	resolved := make([]resolvedWork, 0, 1)
	var unresolved []string
	for _, work := range works {
		tid, err := strconv.Atoi(work.SyobocalTID)
		if err != nil || tid <= 0 {
			unresolved = append(unresolved, fmt.Sprintf("%q has no valid Syobocal TID", work.Title))
			continue
		}
		programs, err := getSyobocalPrograms(c, client, tid, meta.RecordedDate)
		if err != nil {
			unresolved = append(unresolved, fmt.Sprintf("%q schedule lookup failed: %v", work.Title, err))
			continue
		}
		episode, reason := dateinfer.ResolveUnique(meta.RecordedDate, episodesByWork[work.ID], programs)
		if episode == nil {
			if dateinfer.HasUsableSchedule(meta.RecordedDate, programs) {
				unresolved = append(unresolved, fmt.Sprintf("%q: %s", work.Title, reason))
			}
			continue
		}
		number, ok := matcher.EpisodeNumber(episode)
		if !ok || number != meta.EpisodeNumber {
			continue
		}
		resolved = append(resolved, resolvedWork{work: work, episode: episode, reason: reason})
	}
	if len(unresolved) > 0 {
		return nil, fmt.Errorf("work candidates remain unverified: %s", strings.Join(unresolved, "; "))
	}
	if len(resolved) != 1 {
		return nil, fmt.Errorf("date and episode number resolved %d works", len(resolved))
	}
	match := resolved[0]
	return &matcher.MatchResult{
		Work:       &match.work,
		Episode:    match.episode,
		Confidence: matcher.AutoRenameThreshold,
		Reasons: []string{
			"work title, recording date, and episode number uniquely matched",
			match.reason,
		},
	}, nil
}

func matchDateBackedRelated(meta *parser.RecordingMetadata, works []annict.Work, episodesByWork map[int][]annict.Episode, c *cache.Cache, client syobocalProgramClient) (*matcher.MatchResult, error) {
	if client == nil {
		return nil, fmt.Errorf("syobocal client is unavailable")
	}
	type resolvedWork struct {
		work    annict.Work
		episode *annict.Episode
		reason  string
	}
	var resolved []resolvedWork
	var unresolved []string
	compatibleWorks := 0
	for _, work := range works {
		compatible := false
		for i := range episodesByWork[work.ID] {
			if episodesByWork[work.ID][i].Title != "" && matcher.DateProvenSubtitleMatch(episodesByWork[work.ID][i].Title, meta.Subtitle) {
				compatible = true
				break
			}
		}
		if !compatible {
			continue
		}
		compatibleWorks++
		tid, err := strconv.Atoi(work.SyobocalTID)
		if err != nil || tid <= 0 {
			unresolved = append(unresolved, fmt.Sprintf("%q has no valid Syobocal TID", work.Title))
			continue
		}
		programs, err := getSyobocalPrograms(c, client, tid, meta.RecordedDate)
		if err != nil {
			unresolved = append(unresolved, fmt.Sprintf("%q schedule lookup failed: %v", work.Title, err))
			continue
		}
		if !dateinfer.HasUsableSchedule(meta.RecordedDate, programs) {
			continue
		}
		episode, reason := dateinfer.ResolveUniqueWithSubtitle(meta.RecordedDate, episodesByWork[work.ID], programs, meta.Subtitle)
		if episode == nil {
			unresolved = append(unresolved, fmt.Sprintf("%q: %s", work.Title, reason))
			continue
		}
		resolved = append(resolved, resolvedWork{work: work, episode: episode, reason: reason})
	}
	if compatibleWorks == 0 {
		return nil, fmt.Errorf("no related work has a compatible official subtitle")
	}
	if len(unresolved) > 0 {
		return nil, fmt.Errorf("related work candidates remain unverified: %s", strings.Join(unresolved, "; "))
	}
	if len(resolved) != 1 {
		return nil, fmt.Errorf("date and subtitle resolved %d related works", len(resolved))
	}
	match := resolved[0]
	return &matcher.MatchResult{
		Work:       &match.work,
		Episode:    match.episode,
		Confidence: matcher.AutoRenameThreshold,
		Reasons: []string{
			"related work title and date-proven subtitle matched",
			match.reason,
		},
	}, nil
}

func getSyobocalPrograms(c *cache.Cache, client syobocalProgramClient, tid int, date time.Time) ([]syobocal.Program, error) {
	if programs, ok := c.GetSyobocalPrograms(tid, date); ok {
		return programs, nil
	}
	programs, err := client.GetPrograms(tid, date)
	if err != nil {
		return nil, err
	}
	_ = c.SetSyobocalPrograms(tid, date, programs)
	return programs, nil
}

func observeScheduleAnchor(meta *parser.RecordingMetadata, result *matcher.MatchResult, c *cache.Cache, client syobocalProgramClient, batch *batchScheduleContext) (string, error) {
	tid, err := strconv.Atoi(result.Work.SyobocalTID)
	if err != nil || tid <= 0 {
		return "", fmt.Errorf("annict work %q has no valid Syobocal TID", result.Work.Title)
	}
	programs, err := getSyobocalPrograms(c, client, tid, meta.RecordedDate)
	if err != nil {
		return "", err
	}
	channelID, reason := dateinfer.AnchorChannel(meta.RecordedDate, result.Episode, programs)
	if channelID <= 0 {
		return "", errors.New(reason)
	}
	episodeNumber, _ := matcher.MatchResultEpisodeNumber(result)
	key := fmt.Sprintf("%s:%d", meta.RecordedDate.In(time.FixedZone("JST", 9*60*60)).Format("2006-01-02"), episodeNumber)
	batch.record(result.Work.ID, channelID, key)
	return reason, nil
}

func searchWork(client *annict.Client, c *cache.Cache, title string, wc map[string][]annict.Work, ec map[int][]annict.Episode) ([]annict.Work, error) {
	// Check in-memory cache first (cheapest, and populated even for
	// ambiguous results so repeated files of the same show within this run
	// don't hit the Annict API again).
	if works, ok := wc[title]; ok {
		return works, nil
	}

	// Check persistent disk cache (only ever stores unambiguous matches).
	// Revalidate the title so a stale cache entry produced by an older matching
	// rule cannot suppress a fresh API search for its full TTL.
	if cached, ok := c.GetWork(title); ok {
		works := matcher.MatchingWorks(title, []annict.Work{*cached})
		if len(works) > 0 {
			wc[title] = works
			return works, nil
		}
	}

	// Search Annict
	works, episodesByWork, err := client.SearchWorks(title)
	if err != nil {
		return nil, err
	}

	// Annict search is intentionally fuzzy. Match uses stricter normalized
	// exact/substring rules, so filter by those same rules before fetching and
	// caching episodes for every raw search result.
	works = matcher.MatchingWorks(title, works)

	wc[title] = works
	if len(works) == 1 {
		_ = c.SetWork(title, &works[0])
	}

	// The GraphQL search response already includes up to 100 episodes per
	// work. Reuse them directly instead of a redundant REST call, but only
	// when they fully cover the work's known episode count — otherwise
	// getEpisodes falls back to the paginated REST fetch as usual.
	for _, w := range works {
		episodes, ok := episodesByWork[w.ID]
		if !ok || !episodesComplete(w, episodes) {
			continue
		}
		if _, cached := ec[w.ID]; cached {
			continue
		}
		ec[w.ID] = episodes
		_ = c.SetEpisodes(w.ID, episodes)
	}

	return works, nil
}

const relatedWorkCachePrefix = "\x00related:"
const specialWorkCachePrefix = "\x00special:"

func searchRelatedWorks(client *annict.Client, c *cache.Cache, title string, wc map[string][]annict.Work, ec map[int][]annict.Episode) ([]annict.Work, error) {
	cacheKey := relatedWorkCachePrefix + title
	if works, ok := wc[cacheKey]; ok {
		return works, nil
	}

	works, episodesByWork, err := client.SearchWorks(title)
	if err != nil {
		return nil, err
	}
	works = matcher.MatchingRelatedWorks(title, works)

	for _, work := range works {
		if episodes, ok := episodesByWork[work.ID]; ok && episodesComplete(work, episodes) {
			if _, cached := ec[work.ID]; !cached {
				ec[work.ID] = episodes
				_ = c.SetEpisodes(work.ID, episodes)
			}
		}
	}
	for _, work := range works {
		if _, ok := ec[work.ID]; ok {
			continue
		}
		if _, err := getEpisodes(client, c, work.ID, ec); err != nil {
			return nil, fmt.Errorf("get episodes for related work %q: %w", work.Title, err)
		}
	}
	wc[cacheKey] = works
	return works, nil
}

func searchSpecialWorks(client *annict.Client, c *cache.Cache, title string, wc map[string][]annict.Work, ec map[int][]annict.Episode) ([]annict.Work, error) {
	cacheKey := specialWorkCachePrefix + title
	if works, ok := wc[cacheKey]; ok {
		return works, nil
	}

	works, episodesByWork, err := client.SearchWorks(title)
	if err != nil {
		return nil, err
	}
	works = matcher.MatchingSpecialWorks(title, works)
	// A special-work fallback must not fan out over a fuzzy search result.
	// Requiring one explicitly labelled work both preserves uniqueness and
	// avoids fetching hundreds of unrelated episode lists for generic titles.
	if len(works) != 1 {
		wc[cacheKey] = nil
		return nil, nil
	}

	for _, work := range works {
		if episodes, ok := episodesByWork[work.ID]; ok && episodesComplete(work, episodes) {
			if _, cached := ec[work.ID]; !cached {
				ec[work.ID] = episodes
				_ = c.SetEpisodes(work.ID, episodes)
			}
		}
	}
	for _, work := range works {
		if _, ok := ec[work.ID]; ok {
			continue
		}
		if _, err := getEpisodes(client, c, work.ID, ec); err != nil {
			return nil, fmt.Errorf("get episodes for special work %q: %w", work.Title, err)
		}
	}
	wc[cacheKey] = works
	return works, nil
}

// episodesComplete reports whether episodes (as returned alongside a
// GraphQL work search) fully covers the work's known episode count, i.e.
// it's safe to use directly instead of falling back to a full REST fetch.
func episodesComplete(w annict.Work, episodes []annict.Episode) bool {
	return w.EpisodesCount > 0 && len(episodes) >= w.EpisodesCount
}

func getEpisodes(client *annict.Client, c *cache.Cache, workID int, ec map[int][]annict.Episode) ([]annict.Episode, error) {
	// Check in-memory cache first (cheapest)
	if eps, ok := ec[workID]; ok {
		return eps, nil
	}

	// Check disk cache
	if cached, ok := c.GetEpisodes(workID); ok {
		ec[workID] = cached
		return cached, nil
	}

	// Fetch from API
	episodes, err := client.GetEpisodes(workID)
	if err != nil {
		return nil, err
	}

	_ = c.SetEpisodes(workID, episodes)
	ec[workID] = episodes
	return episodes, nil
}

// programsCacheKey caches a work's programs per recorded date, not just per
// work ID: the fetched window (date-1day .. date+2days) depends entirely on
// the date, so two files for the same work on different dates must not
// share a cache entry — see getPrograms.
type programsCacheKey struct {
	WorkID int
	Date   string // date formatted as 2006-01-02
}

func getPrograms(client *annict.Client, workID int, date time.Time, pc map[programsCacheKey][]annict.Program) ([]annict.Program, error) {
	key := programsCacheKey{WorkID: workID, Date: date.Format("2006-01-02")}

	// Check in-memory cache (programs are date-sensitive, not cached to disk)
	if progs, ok := pc[key]; ok {
		return progs, nil
	}

	since := date.AddDate(0, 0, -1)
	until := date.AddDate(0, 0, 2)
	programs, err := client.GetPrograms(workID, since, until)
	if err != nil {
		return nil, err
	}

	pc[key] = programs
	return programs, nil
}

func collectFiles(target string, recursive bool) ([]string, error) {
	return collectFilesWithWalker(target, recursive, filepath.WalkDir)
}

type walkDirFunc func(string, fs.WalkDirFunc) error

func collectFilesWithWalker(target string, recursive bool, walk walkDirFunc) ([]string, error) {
	info, err := os.Lstat(target)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", target, err)
	}

	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("target is not a regular file: %s", target)
		}
		if !isSupportedRecordingExtension(target) {
			return nil, fmt.Errorf("unsupported recording extension: %s", filepath.Ext(target))
		}
		return []string{target}, nil
	}

	var files []string
	appendRecording := func(path string, entry fs.DirEntry) error {
		if !isSupportedRecordingExtension(path) {
			return nil
		}
		entryInfo, err := entry.Info()
		if err != nil {
			return fmt.Errorf("stat candidate %s: %w", path, err)
		}
		if entryInfo.Mode().IsRegular() {
			files = append(files, path)
		}
		return nil
	}

	if recursive {
		err = walk(target, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == metadata.BackupDirectory {
					return filepath.SkipDir
				}
				return nil
			}
			return appendRecording(path, d)
		})
		if err != nil {
			return nil, fmt.Errorf("walk dir %s: %w", target, err)
		}
	} else {
		entries, err := os.ReadDir(target)
		if err != nil {
			return nil, fmt.Errorf("read dir %s: %w", target, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if err := appendRecording(filepath.Join(target, e.Name()), e); err != nil {
				return nil, err
			}
		}
	}

	return files, nil
}

func isSupportedRecordingExtension(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".ts", ".mkv", ".m4v", ".m2ts":
		return true
	default:
		return false
	}
}

func validateTargetArgs(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("expected exactly one file or directory, got %d", len(args))
	}
	return nil
}

func validateConfidenceThreshold(value int) error {
	if value < 0 || value > 100 {
		return fmt.Errorf("confidence must be between 0 and 100: %d", value)
	}
	return nil
}

// loadTokenFromDotenv looks for .env in target's own directory (or target
// itself, if it is a directory) and its parent directories.
func loadTokenFromDotenv(target string) string {
	return loadEnvFromDotenv(target, "ANNICT_ACCESS_TOKEN")
}

func loadEnvFromDotenv(target, key string) string {
	dir := target
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		dir = filepath.Dir(target)
	}

	absolute, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	dir = absolute
	for {
		if token, ok := readEnvFromFile(filepath.Join(dir, ".env"), key); ok {
			return token
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached the filesystem root (e.g. "/" or "C:\"); filepath.Dir
			// is a no-op there on every OS, so stop instead of looping forever.
			break
		}
		dir = parent
	}
	return ""
}

// readTokenFromEnvFile reads ANNICT_ACCESS_TOKEN from a dotenv-style file.
func readTokenFromEnvFile(path string) (string, bool) {
	return readEnvFromFile(path, "ANNICT_ACCESS_TOKEN")
}

func readEnvFromFile(path, wantedKey string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(key), "export "))
		if key != wantedKey {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && ((value[0] == '\'' && value[len(value)-1] == '\'') || (value[0] == '"' && value[len(value)-1] == '"')) {
			value = value[1 : len(value)-1]
		}
		if value == "" {
			continue
		}
		return value, true
	}
	return "", false
}
