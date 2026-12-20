package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yude/anime-renamer/internal/annict"
	"github.com/yude/anime-renamer/internal/cache"
	"github.com/yude/anime-renamer/internal/dateinfer"
	"github.com/yude/anime-renamer/internal/epgstation"
	"github.com/yude/anime-renamer/internal/matcher"
	"github.com/yude/anime-renamer/internal/normalize"
	"github.com/yude/anime-renamer/internal/parser"
	"github.com/yude/anime-renamer/internal/syobocal"
	"github.com/yude/anime-renamer/internal/tsmeta"
	"golang.org/x/text/unicode/norm"
)

type embeddedRecording struct {
	broadcast      *tsmeta.Broadcast
	metadata       *parser.RecordingMetadata
	fileHasEpisode bool
	fileEpisode    string
	fileSubtitle   string
}

func isTransportStream(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".m2ts" || ext == ".ts"
}

// The filename retains its identity: embedded metadata may fill missing fields
// but cannot replace a different title, episode, date or complete subtitle.
func mergeEmbeddedRecording(file *parser.RecordingMetadata, broadcast *tsmeta.Broadcast) (*parser.RecordingMetadata, *embeddedRecording, error) {
	date := broadcast.StartedAt.Format("20060102")
	name, err := parser.ParseBroadcastFilename(broadcast.Name + " (" + date + ").ts")
	if err != nil {
		return nil, nil, err
	}
	if corrected, ok := matcher.CorrectMetadataSubtitle(name); ok {
		name = corrected
	}
	program, err := recordingMetadata(name, &epgstation.Recording{Name: broadcast.Name, Description: broadcast.Description, Extended: broadcast.Extended})
	if err != nil {
		return nil, nil, err
	}
	if corrected, ok := matcher.CorrectMetadataSubtitle(program); ok {
		program = corrected
	}
	program, err = combineRecordingIdentity(name, program)
	if err != nil {
		return nil, nil, fmt.Errorf("EIT name and description disagree: %w", err)
	}
	merged, err := combineRecordingIdentity(file, program)
	if err != nil {
		return nil, nil, err
	}
	// A selection rebroadcast's "[終]" marks the end of the selection block,
	// never the series finale; however, when the embedded EIT explicitly
	// supplies both an original episode number and subtitle, unwrap the
	// trailing selection label so Annict can strictly verify that episode.
	if (program.EpisodeNumber > 0 || program.EpisodeLabel != "") && program.Subtitle != "" {
		if unwrapped, ok := unwrapSelectionBroadcastTitle(merged.WorkTitle); ok {
			merged.WorkTitle = unwrapped
			merged.FinalEpisode = false
			programCopy := *program
			programCopy.WorkTitle = unwrapped
			programCopy.FinalEpisode = false
			program = &programCopy
		}
	}
	fileHasEpisode := file.EpisodeNumber > 0 || file.EpisodeLabel != ""
	fileEpisode := ""
	if fileHasEpisode {
		fileEpisode = matcher.MetadataEpisodeLabel(file)
	}
	return merged, &embeddedRecording{
		broadcast:      broadcast,
		metadata:       program,
		fileHasEpisode: fileHasEpisode,
		fileEpisode:    fileEpisode,
		fileSubtitle:   file.Subtitle,
	}, nil
}

func unwrapSelectionBroadcastTitle(title string) (string, bool) {
	trimmed := strings.TrimSpace(title)
	for _, suffix := range []string{"セレクション放送", "セレクション再放送"} {
		if !strings.HasSuffix(trimmed, suffix) {
			continue
		}
		base := strings.TrimSpace(strings.TrimSuffix(trimmed, suffix))
		for _, pair := range [][2]string{{"「", "」"}, {"『", "』"}} {
			if strings.HasPrefix(base, pair[0]) && strings.HasSuffix(base, pair[1]) {
				inner := strings.TrimSpace(base[len(pair[0]) : len(base)-len(pair[1])])
				if inner != "" {
					base = inner
				}
				break
			}
		}
		if base != "" {
			return base, true
		}
	}
	return title, false
}

var trailingWaveDashTitleQualifier = regexp.MustCompile(`[\s\x{3000}]*[~〜～][^~〜～\r\n]+[~〜～]$`)

// hasWaveDashTitleQualifier reports whether qualified equals base plus a
// single trailing wave-dash subtitle qualifier (for example "作品" and
// "作品 ～副題～"), matching the leading header format appended by
// recordingMetadata from an EPG description.
func hasWaveDashTitleQualifier(base, qualified string) bool {
	trimmed := strings.TrimSpace(qualified)
	loc := trailingWaveDashTitleQualifier.FindStringIndex(trimmed)
	if loc == nil || loc[0] == 0 {
		return false
	}
	prefix := strings.TrimSpace(trimmed[:loc[0]])
	return prefix != "" && normalize.NormalizeTitleForMatch(prefix) == normalize.NormalizeTitleForMatch(base)
}

func combineRecordingIdentity(file, program *parser.RecordingMetadata) (*parser.RecordingMetadata, error) {
	fileNumber, epgNumber := matcher.MetadataEpisodeLabel(file), matcher.MetadataEpisodeLabel(program)
	fileHasNumber := file.EpisodeNumber > 0 || file.EpisodeLabel != ""
	epgHasNumber := program.EpisodeNumber > 0 || program.EpisodeLabel != ""
	mergedTitle := file.WorkTitle
	if normalize.NormalizeTitleForMatch(file.WorkTitle) != normalize.NormalizeTitleForMatch(program.WorkTitle) {
		switch {
		case hasWaveDashTitleQualifier(file.WorkTitle, program.WorkTitle):
			// EPG descriptions can carry the official wave-dash work subtitle
			// omitted from the broadcast programme name or filename.
			mergedTitle = program.WorkTitle
		case matcher.IsExplicitSeriesContinuation(program.WorkTitle, file.WorkTitle) &&
			fileHasNumber && epgHasNumber && fileNumber == epgNumber &&
			file.Subtitle != "" && program.Subtitle != "":
			// A recording already renamed to its explicit continuation work
			// (for example "刃牙道 第2クール #24 「絶技」.m2ts") still carries
			// the base broadcast title in its embedded EIT. Retain the more
			// specific filename work title only when both episode number and
			// subtitle independently agree.
		default:
			return nil, fmt.Errorf("work titles differ: %q / %q", file.WorkTitle, program.WorkTitle)
		}
	}
	if !file.RecordedDate.IsZero() && file.RecordedDate.Format("2006-01-02") != program.RecordedDate.Format("2006-01-02") {
		return nil, fmt.Errorf("recording dates differ")
	}
	if fileHasNumber && epgHasNumber && fileNumber != epgNumber {
		return nil, fmt.Errorf("episode labels differ: %s / %s", fileNumber, epgNumber)
	}
	if file.Subtitle != "" && program.Subtitle != "" && !normalize.Compare(file.Subtitle, program.Subtitle) {
		equivalent := matcher.SubtitlesEquivalent(file.Subtitle, program.Subtitle)
		if !equivalent && fileHasNumber && epgHasNumber && fileNumber == epgNumber {
			equivalent = matcher.SubtitleEquivalentForVerification(file.Subtitle, program.Subtitle)
		}
		if !equivalent {
			return nil, fmt.Errorf("subtitles differ: %q / %q", file.Subtitle, program.Subtitle)
		}
	}
	merged := *file
	merged.WorkTitle = mergedTitle
	if !fileHasNumber {
		merged.EpisodeNumber, merged.EpisodeLabel = program.EpisodeNumber, program.EpisodeLabel
	}
	if merged.Subtitle == "" {
		merged.Subtitle = program.Subtitle
	}
	if merged.RecordedDate.IsZero() {
		merged.RecordedDate = program.RecordedDate
	}
	merged.FinalEpisode = merged.FinalEpisode || program.FinalEpisode
	return &merged, nil
}

func verifyEmbeddedMatch(meta *parser.RecordingMetadata, embedded *embeddedRecording, result *matcher.MatchResult, works []annict.Work, ec map[int][]annict.Episode, c *cache.Cache, runtime *processingContext) error {
	if result != nil && result.Work != nil && result.Episode == nil && result.RecordingEpisode != nil {
		verified, err := matchEmbeddedFractionalSpecial(meta, embedded, works, ec, c, runtime)
		if err != nil {
			return err
		}
		if verified.Work.ID != result.Work.ID || verified.RecordingEpisode == nil || verified.RecordingEpisode.Label != result.RecordingEpisode.Label || verified.RecordingEpisode.Subtitle != result.RecordingEpisode.Subtitle {
			return fmt.Errorf("embedded broadcast schedule identifies a different special episode")
		}
		return nil
	}
	if result == nil || result.Work == nil || result.Episode == nil {
		return fmt.Errorf("work and episode are not uniquely identified")
	}
	if _, err := resolveEmbeddedWork(meta, works, result, ec); err != nil {
		return err
	}
	epg := embedded.metadata
	if (epg.EpisodeNumber > 0 || epg.EpisodeLabel != "") && epg.Subtitle != "" {
		label, ok := matcher.MatchResultEpisodeLabel(result)
		if !ok || label != matcher.MetadataEpisodeLabel(epg) {
			return fmt.Errorf("embedded explicit episode/subtitle conflicts with Annict")
		}
		if matcher.EpisodeTitleUnavailable(result.Episode.Title) {
			// When Annict has no subtitle yet (for example immediately after
			// broadcast), allow confirmation only for an integer episode
			// where both the original filename and TS EPG independently
			// agree on the same episode number and equivalent subtitle.
			if result.OutputEpisodeLabel != "" || epg.EpisodeLabel != "" ||
				!embedded.fileHasEpisode || embedded.fileEpisode != label ||
				embedded.fileSubtitle == "" || !matcher.SubtitleEquivalentForVerification(embedded.fileSubtitle, epg.Subtitle) {
				return fmt.Errorf("embedded explicit episode/subtitle conflicts with Annict")
			}
		} else if !matcher.SubtitleEquivalentForVerification(result.Episode.Title, epg.Subtitle) {
			return fmt.Errorf("embedded explicit episode/subtitle conflicts with Annict")
		}
		matched, matches := matcher.UniqueEpisodeByPublicLabel(ec[result.Work.ID], label)
		if matches != 1 {
			return fmt.Errorf("embedded episode maps to %d Annict episodes", matches)
		}
		if matched.ID != result.Episode.ID {
			return fmt.Errorf("embedded episode has conflicting Annict identities")
		}
		return nil
	}
	// When filename, embedded EPG, and Annict all carry the exact same public
	// integer episode number, that number uniquely identifies the selected
	// Annict episode, and any present subtitles agree, no external broadcast
	// schedule is required to corroborate what all three sources agree on.
	// Missing numbers on either the filename or EPG side still fall through
	// to the strict schedule check below.
	if err := verifyEmbeddedDirectAgreement(meta, embedded, result, ec); err == nil {
		return nil
	}
	// A station name or a bare episode number is insufficient by itself.
	verified, err := matchEmbeddedSchedule(meta, embedded, works, ec, c, runtime)
	if err != nil {
		return err
	}
	if verified.Work.ID != result.Work.ID || verified.Episode.ID != result.Episode.ID {
		return fmt.Errorf("embedded broadcast schedule identifies a different episode")
	}
	return nil
}

// embeddedCandidateWorks returns the Annict works eligible for TS verification.
// It requires at least one exact base-title match (never accepting substring
// fallback works) and then expands to explicitly labelled continuations and
// year-labelled remakes via MatchingRelatedWorks.
func embeddedCandidateWorks(title string, works []annict.Work) []annict.Work {
	base := matcher.MatchingWorks(title, works)
	if len(base) == 0 {
		return nil
	}
	want := normalize.NormalizeTitleForMatch(title)
	hasExactBase := false
	for _, w := range base {
		if normalize.NormalizeTitleForMatch(w.Title) == want {
			hasExactBase = true
			break
		}
	}
	if !hasExactBase {
		return nil
	}
	return matcher.MatchingRelatedWorks(title, works)
}

// resolveEmbeddedWork accepts the normal single-work match and, when the
// base title cannot provide the episode, an explicitly named continuation
// (Season2, 第2クール, remake year, …) that uniquely owns the selected
// public label and subtitle. Any ambiguity across related works still fails.
func resolveEmbeddedWork(meta *parser.RecordingMetadata, works []annict.Work, result *matcher.MatchResult, ec map[int][]annict.Episode) (*annict.Work, error) {
	matching := matcher.MatchingWorks(meta.WorkTitle, works)
	if len(matching) == 1 && matching[0].ID == result.Work.ID && normalize.NormalizeTitleForMatch(result.Work.Title) == normalize.NormalizeTitleForMatch(meta.WorkTitle) {
		return &matching[0], nil
	}
	related := embeddedCandidateWorks(meta.WorkTitle, works)
	found := false
	for _, w := range related {
		if w.ID == result.Work.ID {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("work and episode are not uniquely identified")
	}
	label, ok := matcher.MatchResultEpisodeLabel(result)
	if !ok {
		return nil, fmt.Errorf("work and episode are not uniquely identified")
	}
	for _, w := range related {
		if w.ID == result.Work.ID {
			continue
		}
		if w.EpisodesCount > 0 && len(ec[w.ID]) == 0 {
			return nil, fmt.Errorf("work and episode are not uniquely identified")
		}
		for i := range ec[w.ID] {
			e := &ec[w.ID][i]
			if !matcher.EpisodeMatchesPublicLabel(e, label) {
				continue
			}
			if meta.Subtitle == "" || e.Title == "" {
				return nil, fmt.Errorf("work and episode are not uniquely identified")
			}
			if result.Episode.Title == "" || !matcher.SubtitleEquivalentForVerification(result.Episode.Title, meta.Subtitle) {
				return nil, fmt.Errorf("work and episode are not uniquely identified")
			}
			if matcher.SubtitleEquivalentForVerification(e.Title, meta.Subtitle) {
				return nil, fmt.Errorf("work and episode are not uniquely identified")
			}
		}
	}
	return result.Work, nil
}

// verifyEmbeddedDirectAgreement proves the Annict selection from three-way
// agreement of the original filename, embedded EPG, and Annict alone. Both
// the filename and embedded EPG must independently supply the same explicit
// positive integer episode number, any present subtitles must be equivalent
// to the Annict title, and the public label must uniquely name result.Episode.
func verifyEmbeddedDirectAgreement(meta *parser.RecordingMetadata, embedded *embeddedRecording, result *matcher.MatchResult, ec map[int][]annict.Episode) error {
	epg := embedded.metadata
	resultLabel, ok := matcher.MatchResultEpisodeLabel(result)
	if !ok {
		return fmt.Errorf("embedded episode has no verifiable public label")
	}
	if result.OutputEpisodeLabel != "" || epg.EpisodeLabel != "" || meta.EpisodeLabel != "" {
		return fmt.Errorf("fractional episodes require an explicit subtitle match")
	}
	if !embedded.fileHasEpisode || (epg.EpisodeNumber <= 0 && epg.EpisodeLabel == "") {
		return fmt.Errorf("direct agreement requires explicit episode numbers in both filename and TS EPG")
	}
	if embedded.fileEpisode != resultLabel || matcher.MetadataEpisodeLabel(epg) != resultLabel {
		return fmt.Errorf("episode labels do not agree across filename, TS EPG, and Annict")
	}
	if epg.Subtitle != "" {
		if result.Episode.Title == "" || !matcher.SubtitleEquivalentForVerification(result.Episode.Title, epg.Subtitle) {
			return fmt.Errorf("embedded subtitle conflicts with Annict")
		}
	}
	if embedded.fileSubtitle != "" {
		if result.Episode.Title == "" || !matcher.SubtitleEquivalentForVerification(result.Episode.Title, embedded.fileSubtitle) {
			return fmt.Errorf("filename subtitle conflicts with Annict")
		}
	}
	if meta.Subtitle != "" {
		if result.Episode.Title == "" || !matcher.SubtitleEquivalentForVerification(result.Episode.Title, meta.Subtitle) {
			return fmt.Errorf("subtitle conflicts with Annict")
		}
	}
	matched, matches := matcher.UniqueEpisodeByPublicLabel(ec[result.Work.ID], resultLabel)
	if matches != 1 {
		return fmt.Errorf("embedded episode maps to %d Annict episodes", matches)
	}
	if matched.ID != result.Episode.ID {
		return fmt.Errorf("embedded episode has conflicting Annict identities")
	}
	return nil
}

func matchEmbeddedSchedule(meta *parser.RecordingMetadata, embedded *embeddedRecording, works []annict.Work, ec map[int][]annict.Episode, c *cache.Cache, runtime *processingContext) (*matcher.MatchResult, error) {
	if meta.EpisodeLabel != "" {
		return nil, fmt.Errorf("fractional episode cannot be verified by integer broadcast schedule")
	}
	scheduleWorks := embeddedCandidateWorks(meta.WorkTitle, works)
	if len(scheduleWorks) == 0 {
		return nil, fmt.Errorf("embedded programme has no unique work/schedule source")
	}
	if runtime == nil || runtime.syobocalClient == nil {
		return nil, fmt.Errorf("embedded programme has no unique work/schedule source")
	}
	channels, ok := runtime.syobocalClient.(interface {
		GetChannels() ([]syobocal.Channel, error)
	})
	if !ok {
		return nil, fmt.Errorf("channel catalogue is unavailable")
	}
	if runtime.syobocalChannels == nil {
		var err error
		runtime.syobocalChannels, err = channels.GetChannels()
		if err != nil {
			return nil, err
		}
	}
	channelID, count := resolveEmbeddedChannelID(runtime.syobocalChannels, embedded.broadcast.Channel)
	if count != 1 {
		return nil, fmt.Errorf("embedded channel maps to %d schedule channels", count)
	}
	type scheduleResolution struct {
		work    annict.Work
		episode *annict.Episode
		count   int
		reason  string
	}
	var resolved []scheduleResolution
	var details []string
	for _, work := range scheduleWorks {
		tid, err := strconv.Atoi(work.SyobocalTID)
		if err != nil || tid <= 0 {
			details = append(details, fmt.Sprintf("%q has no Syobocal TID", work.Title))
			continue
		}
		programs, err := getSyobocalPrograms(c, runtime.syobocalClient, tid, meta.RecordedDate)
		if err != nil {
			details = append(details, fmt.Sprintf("%q schedule lookup failed: %v", work.Title, err))
			continue
		}
		var rows []syobocal.Program
		conflict := false
		for _, p := range programs {
			if p.Deleted || p.Warn || p.ChannelID != channelID || !p.StartedAt.Equal(embedded.broadcast.StartedAt) || !p.EndedAt.Equal(embedded.broadcast.EndedAt) {
				continue
			}
			if p.Count <= 0 {
				details = append(details, fmt.Sprintf("%q: schedule has no explicit episode for the broadcast time", work.Title))
				conflict = true
				break
			}
			if meta.EpisodeNumber > 0 && p.Count != meta.EpisodeNumber {
				details = append(details, fmt.Sprintf("%q: embedded episode conflicts with the broadcast schedule", work.Title))
				conflict = true
				break
			}
			rows = append(rows, p)
		}
		if conflict {
			continue
		}
		if len(rows) == 0 {
			details = append(details, fmt.Sprintf("%q: schedule has no explicit episode for the broadcast time", work.Title))
			continue
		}
		rowCount := rows[0].Count
		mixedCount := false
		for _, row := range rows[1:] {
			if row.Count != rowCount {
				mixedCount = true
				break
			}
		}
		if mixedCount {
			details = append(details, fmt.Sprintf("%q: schedule has conflicting episode counts for the broadcast time", work.Title))
			continue
		}
		episode, reason := dateinfer.ResolveUniqueWithSubtitle(meta.RecordedDate, ec[work.ID], rows, meta.Subtitle)
		if episode == nil {
			episode, reason = resolveEmbeddedScheduleEpisodeByPublicLabel(meta.RecordedDate, ec[work.ID], rows, meta.Subtitle, reason)
			if episode == nil {
				details = append(details, fmt.Sprintf("%q: %s", work.Title, reason))
				continue
			}
		}
		if !matcher.EpisodeMatchesPublicLabel(episode, strconv.Itoa(rowCount)) {
			details = append(details, fmt.Sprintf("%q: schedule episode lacks a matching explicit Annict label", work.Title))
			continue
		}
		// A date-only broadcast proves an Annict episode with a subtitle
		// only when the schedule itself supplies a matching subtitle.
		// Without it, a bare count cannot corroborate the official title.
		if episode.Title != "" && meta.Subtitle == "" {
			corroborated := false
			for _, row := range rows {
				if row.Subtitle != "" && scheduleSubtitleMatches(episode.Title, row.Subtitle) {
					corroborated = true
					break
				}
			}
			if !corroborated {
				details = append(details, fmt.Sprintf("%q: schedule has no explicit episode and subtitle", work.Title))
				continue
			}
		}
		workCopy := work
		resolved = append(resolved, scheduleResolution{work: workCopy, episode: episode, count: rowCount, reason: reason})
	}
	if len(resolved) != 1 {
		if len(details) > 0 {
			return nil, fmt.Errorf("embedded broadcast schedule is unverified: %s", strings.Join(details, "; "))
		}
		return nil, fmt.Errorf("embedded broadcast schedule is unverified: schedule resolved %d works", len(resolved))
	}
	match := resolved[0]
	result := &matcher.MatchResult{
		Work:       &match.work,
		Episode:    match.episode,
		Confidence: matcher.AutoRenameThreshold,
		Reasons:    []string{"embedded channel and exact start/end times matched the broadcast schedule", match.reason},
	}
	if num, ok := matcher.EpisodeNumber(match.episode); !ok || num != match.count {
		result.OutputEpisodeNumber = match.count
	}
	return result, nil
}

// resolveEmbeddedScheduleEpisodeByPublicLabel handles episodes whose broadcast
// count is stored in Annict's NumberText (for example Number=7, NumberText=第55話)
// rather than Number, applying the same date, uniqueness, and subtitle checks
// as dateinfer.ResolveUniqueWithSubtitle.
func resolveEmbeddedScheduleEpisodeByPublicLabel(date time.Time, episodes []annict.Episode, rows []syobocal.Program, fileSubtitle, fallbackReason string) (*annict.Episode, string) {
	if date.IsZero() || len(rows) == 0 {
		return nil, fallbackReason
	}
	jst := time.FixedZone("JST", 9*60*60)
	dateKey := date.In(jst).Format("2006-01-02")
	count := rows[0].Count
	for _, row := range rows {
		if row.Count != count || row.StartedAt.In(jst).Format("2006-01-02") != dateKey {
			return nil, fallbackReason
		}
	}
	matched, matches := matcher.UniqueEpisodeByPublicLabel(episodes, strconv.Itoa(count))
	if matches != 1 {
		return nil, fallbackReason
	}
	if matched.Title != "" {
		for _, row := range rows {
			if row.Subtitle != "" && !scheduleSubtitleMatches(matched.Title, row.Subtitle) {
				return nil, fmt.Sprintf("schedule subtitle %q conflicts with Annict subtitle %q", row.Subtitle, matched.Title)
			}
		}
	}
	if fileSubtitle != "" {
		if matched.Title == "" {
			return nil, "filename subtitle cannot be verified because the Annict subtitle is missing"
		}
		if !scheduleSubtitleMatches(matched.Title, fileSubtitle) {
			return nil, fmt.Sprintf("filename subtitle %q conflicts with Annict subtitle %q", fileSubtitle, matched.Title)
		}
	}
	return matched, fmt.Sprintf("schedule uniquely identified Annict episode %d from %d broadcast row(s)", count, len(rows))
}

func scheduleSubtitleMatches(annictTitle, observed string) bool {
	return normalize.Compare(annictTitle, observed) ||
		matcher.DateProvenSubtitleMatch(annictTitle, observed) ||
		matcher.SubtitleEquivalentForVerification(annictTitle, observed)
}

// matchEmbeddedFractionalSpecial resolves an explicit fractional special (for
// example #6.5 or #7.5) when Annict stores it as a descriptive special (such
// as NumberText="特番", Title="総集編") rather than a fractional NumberText.
// Confirmation requires all of:
//   - a canonical fractional label from the filename and/or TS EIT (0x4d/0x4e)
//   - an exact single Annict work match with a Syobocal TID
//   - clean, non-warned Syobocal broadcast row(s) matching exact TS channel and
//     start/end times with Count==0 and non-empty ProgItem <SubTitle>
//   - exactly one matching descriptive Annict special at the same episode
//     position whose title agrees with the schedule subtitle (and any observed
//     file/EIT subtitle).
func matchEmbeddedFractionalSpecial(meta *parser.RecordingMetadata, embedded *embeddedRecording, works []annict.Work, ec map[int][]annict.Episode, c *cache.Cache, runtime *processingContext) (*matcher.MatchResult, error) {
	if meta == nil || embedded == nil || embedded.broadcast == nil || meta.RecordedDate.IsZero() {
		return nil, fmt.Errorf("embedded broadcast metadata is required for fractional special verification")
	}
	label, ok := parser.CanonicalFractionalNumber(meta.EpisodeLabel)
	if !ok || label != meta.EpisodeLabel {
		return nil, fmt.Errorf("invalid fractional episode label %q", meta.EpisodeLabel)
	}
	intPart, _, foundDot := strings.Cut(label, ".")
	baseNum, err := strconv.Atoi(intPart)
	if !foundDot || err != nil || baseNum <= 0 {
		return nil, fmt.Errorf("fractional episode %q has no positive base number", label)
	}
	matching := matcher.MatchingWorks(meta.WorkTitle, works)
	if len(matching) != 1 || normalize.NormalizeTitleForMatch(matching[0].Title) != normalize.NormalizeTitleForMatch(meta.WorkTitle) {
		return nil, fmt.Errorf("fractional special work is not uniquely identified")
	}
	work := matching[0]
	tid, err := strconv.Atoi(work.SyobocalTID)
	if err != nil || tid <= 0 || runtime == nil || runtime.syobocalClient == nil {
		return nil, fmt.Errorf("fractional special has no Syobocal schedule source")
	}
	channels, ok := runtime.syobocalClient.(interface {
		GetChannels() ([]syobocal.Channel, error)
	})
	if !ok {
		return nil, fmt.Errorf("channel catalogue is unavailable")
	}
	if runtime.syobocalChannels == nil {
		runtime.syobocalChannels, err = channels.GetChannels()
		if err != nil {
			return nil, err
		}
	}
	channelID, chCount := resolveEmbeddedChannelID(runtime.syobocalChannels, embedded.broadcast.Channel)
	if chCount != 1 {
		return nil, fmt.Errorf("embedded channel maps to %d schedule channels", chCount)
	}
	programs, err := getSyobocalPrograms(c, runtime.syobocalClient, tid, meta.RecordedDate)
	if err != nil {
		return nil, err
	}
	var rows []syobocal.Program
	for _, p := range programs {
		if p.Deleted || p.ChannelID != channelID || !p.StartedAt.Equal(embedded.broadcast.StartedAt) || !p.EndedAt.Equal(embedded.broadcast.EndedAt) {
			continue
		}
		if p.Warn || p.Count > 0 {
			return nil, fmt.Errorf("broadcast schedule row is not a clean special slot")
		}
		if strings.TrimSpace(p.ProgramSubTitle) == "" {
			return nil, fmt.Errorf("special broadcast schedule row has no program subtitle")
		}
		rows = append(rows, p)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no matching special broadcast schedule row found")
	}

	episodes := ec[work.ID]
	var prevSort, nextSort int
	prevFound, nextFound := false, false
	if ep, count := matcher.UniqueEpisodeByNumber(episodes, baseNum); count == 1 && ep != nil {
		prevSort, prevFound = ep.SortNumber, true
	}
	if ep, count := matcher.UniqueEpisodeByNumber(episodes, baseNum+1); count == 1 && ep != nil {
		nextSort, nextFound = ep.SortNumber, true
	}

	var matched *annict.Episode
	matches := 0
	for i := range episodes {
		e := &episodes[i]
		if !matcher.IsDescriptiveExtraEpisode(e) || strings.TrimSpace(e.Title) == "" {
			continue
		}
		atPosition := false
		if e.Number != nil {
			atPosition = *e.Number == float64(baseNum)
		} else if prevFound && nextFound && e.SortNumber > prevSort && e.SortNumber < nextSort {
			atPosition = true
		}
		if !atPosition {
			continue
		}
		allMatch := true
		for _, row := range rows {
			if !syobocalSpecialSubtitleMatches(work.Title, e.Title, row.ProgramSubTitle) {
				allMatch = false
				break
			}
		}
		if !allMatch {
			continue
		}
		if meta.Subtitle != "" && !matcher.SubtitleEquivalentForVerification(e.Title, meta.Subtitle) {
			continue
		}
		matches++
		matched = e
	}
	if matches != 1 {
		return nil, fmt.Errorf("fractional special %s matched %d Annict special episodes", label, matches)
	}
	workCopy := work
	return &matcher.MatchResult{
		Work:             &workCopy,
		RecordingEpisode: &matcher.RecordingEpisode{Label: label, Subtitle: matched.Title},
		Confidence:       matcher.AutoRenameThreshold,
		Reasons: []string{
			"embedded channel and exact start/end times matched the broadcast schedule",
			fmt.Sprintf("fractional label %s and schedule subtitle %q uniquely corroborated Annict special %q (ID %d)", label, rows[0].ProgramSubTitle, matched.Title, matched.ID),
		},
	}, nil
}

func syobocalSpecialSubtitleMatches(workTitle, annictTitle, progSubTitle string) bool {
	prog := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(progSubTitle), "^"))
	if prog == "" || strings.TrimSpace(annictTitle) == "" {
		return false
	}
	if normalize.Compare(annictTitle, prog) || matcher.SubtitleEquivalentForVerification(annictTitle, prog) {
		return true
	}
	trimmed := prog
	for _, prefix := range []string{"特別番組", "特番"} {
		if strings.HasPrefix(trimmed, prefix) {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			break
		}
	}
	for _, pair := range [][2]string{{"『", "』"}, {"「", "」"}} {
		if strings.HasPrefix(trimmed, pair[0]) {
			if idx := strings.Index(trimmed[len(pair[0]):], pair[1]); idx >= 0 {
				inner := trimmed[len(pair[0]) : len(pair[0])+idx]
				if normalize.NormalizeTitleForMatch(inner) == normalize.NormalizeTitleForMatch(workTitle) {
					rest := strings.TrimSpace(trimmed[len(pair[0])+idx+len(pair[1]):])
					if rest != "" && (normalize.Compare(annictTitle, rest) || matcher.SubtitleEquivalentForVerification(annictTitle, rest)) {
						return true
					}
				}
			}
		}
	}
	return false
}

// resolveEmbeddedChannelID maps a TS channel name to a Syobocal channel,
// tolerating a trailing primary broadcast-slot digit ("1", e.g. BS朝日1 for
// BS朝日) that Syobocal omits. An exact match is preferred; the slot-1 alias
// is only used when the exact name maps to nothing and the alias maps to
// exactly one channel, so distinct channels (including subchannels like "2")
// are never conflated.
func resolveEmbeddedChannelID(channels []syobocal.Channel, name string) (int, int) {
	channelID, count := 0, 0
	for _, ch := range channels {
		if ch.ID > 0 && channelNameKey(ch.Name) == channelNameKey(name) {
			channelID, count = ch.ID, count+1
		}
	}
	if count == 1 {
		return channelID, count
	}
	if count != 0 {
		return 0, count
	}
	alias := broadcastSlotAlias(name)
	if alias == "" || channelNameKey(alias) == channelNameKey(name) {
		return 0, 0
	}
	for _, ch := range channels {
		if ch.ID > 0 && channelNameKey(ch.Name) == channelNameKey(alias) {
			channelID, count = ch.ID, count+1
		}
	}
	return channelID, count
}

// broadcastSlotAlias strips a single trailing primary slot digit ("1" or
// full-width "１") when it follows a non-digit, turning "BS朝日1" or "ＢＳ朝日１"
// into "BS朝日" while leaving multi-digit channel numbers ("BS11") and
// secondary subchannels ("TOKYO MX2", "BS朝日2") untouched.
func broadcastSlotAlias(name string) string {
	folded := norm.NFKC.String(strings.TrimSpace(name))
	runes := []rune(folded)
	if len(runes) < 2 {
		return ""
	}
	if runes[len(runes)-1] != '1' {
		return ""
	}
	prev := runes[len(runes)-2]
	if prev >= '0' && prev <= '9' {
		return ""
	}
	return string(runes[:len(runes)-1])
}
