package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yude/anime-renamer/internal/annict"
	"github.com/yude/anime-renamer/internal/cache"
	"github.com/yude/anime-renamer/internal/dateinfer"
	"github.com/yude/anime-renamer/internal/epgstation"
	"github.com/yude/anime-renamer/internal/matcher"
	"github.com/yude/anime-renamer/internal/normalize"
	"github.com/yude/anime-renamer/internal/parser"
	"github.com/yude/anime-renamer/internal/syobocal"
	"github.com/yude/anime-renamer/internal/tsmeta"
)

type embeddedRecording struct {
	broadcast *tsmeta.Broadcast
	metadata  *parser.RecordingMetadata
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
	program, err := recordingMetadata(name, &epgstation.Recording{Name: broadcast.Name, Description: broadcast.Description})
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
	return merged, &embeddedRecording{broadcast: broadcast, metadata: program}, nil
}

func combineRecordingIdentity(file, program *parser.RecordingMetadata) (*parser.RecordingMetadata, error) {
	if normalize.NormalizeTitleForMatch(file.WorkTitle) != normalize.NormalizeTitleForMatch(program.WorkTitle) {
		return nil, fmt.Errorf("work titles differ: %q / %q", file.WorkTitle, program.WorkTitle)
	}
	if !file.RecordedDate.IsZero() && file.RecordedDate.Format("2006-01-02") != program.RecordedDate.Format("2006-01-02") {
		return nil, fmt.Errorf("recording dates differ")
	}
	fileNumber, epgNumber := matcher.MetadataEpisodeLabel(file), matcher.MetadataEpisodeLabel(program)
	fileHasNumber := file.EpisodeNumber > 0 || file.EpisodeLabel != ""
	epgHasNumber := program.EpisodeNumber > 0 || program.EpisodeLabel != ""
	if fileHasNumber && epgHasNumber && fileNumber != epgNumber {
		return nil, fmt.Errorf("episode labels differ: %s / %s", fileNumber, epgNumber)
	}
	if file.Subtitle != "" && program.Subtitle != "" && !normalize.Compare(file.Subtitle, program.Subtitle) && !matcher.SubtitleEquivalentForVerification(file.Subtitle, program.Subtitle) {
		return nil, fmt.Errorf("subtitles differ: %q / %q", file.Subtitle, program.Subtitle)
	}
	merged := *file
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
	if result == nil || result.Work == nil || result.Episode == nil {
		return fmt.Errorf("work and episode are not uniquely identified")
	}
	if _, err := resolveEmbeddedWork(meta, works, result, ec); err != nil {
		return err
	}
	epg := embedded.metadata
	if (epg.EpisodeNumber > 0 || epg.EpisodeLabel != "") && epg.Subtitle != "" {
		label, ok := matcher.MatchResultEpisodeLabel(result)
		if !ok || label != matcher.MetadataEpisodeLabel(epg) || result.Episode.Title == "" || !matcher.SubtitleEquivalentForVerification(result.Episode.Title, epg.Subtitle) {
			return fmt.Errorf("embedded explicit episode/subtitle conflicts with Annict")
		}
		matches := 0
		for i := range ec[result.Work.ID] {
			e := &ec[result.Work.ID][i]
			if matcher.EpisodeMatchesPublicLabel(e, label) {
				matches++
				if e.ID != result.Episode.ID {
					return fmt.Errorf("embedded episode has conflicting Annict identities")
				}
			}
		}
		if matches != 1 {
			return fmt.Errorf("embedded episode maps to %d Annict episodes", matches)
		}
		return nil
	}
	// The embedded EPG agrees with the filename by construction (merge
	// rejected any conflict). When it already carries the same episode
	// identity that Annict selected — same public number and a compatible
	// subtitle — and that number names exactly one Annict episode, no
	// external schedule is needed to prove what three sources already agree
	// on. The schedule remains a fallback for cases this direct check
	// cannot prove.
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

// resolveEmbeddedWork accepts the normal single-work match and, when the
// base title cannot provide the episode, an explicitly named continuation
// (Season2, 第2クール, remake year, …) that uniquely owns the selected
// public label and subtitle. Any ambiguity across related works still fails.
func resolveEmbeddedWork(meta *parser.RecordingMetadata, works []annict.Work, result *matcher.MatchResult, ec map[int][]annict.Episode) (*annict.Work, error) {
	matching := matcher.MatchingWorks(meta.WorkTitle, works)
	if len(matching) == 1 && matching[0].ID == result.Work.ID && normalize.NormalizeTitleForMatch(result.Work.Title) == normalize.NormalizeTitleForMatch(meta.WorkTitle) {
		return &matching[0], nil
	}
	related := matcher.MatchingRelatedWorks(meta.WorkTitle, works)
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
		for i := range ec[w.ID] {
			e := &ec[w.ID][i]
			if !matcher.EpisodeMatchesPublicLabel(e, label) {
				continue
			}
			if meta.Subtitle == "" {
				return nil, fmt.Errorf("work and episode are not uniquely identified")
			}
			if e.Title != "" && matcher.SubtitleEquivalentForVerification(e.Title, meta.Subtitle) {
				return nil, fmt.Errorf("work and episode are not uniquely identified")
			}
		}
	}
	return result.Work, nil
}

// verifyEmbeddedDirectAgreement proves the Annict selection from the
// agreement of filename, embedded EPG, and Annict alone. It requires the
// embedded number (when present) to equal the selected public label, the
// embedded subtitle (when present) to be equivalent to the Annict title via
// the same predicate that grants full subtitle credit, and the public label
// to name exactly one Annict episode in the selected work.
func verifyEmbeddedDirectAgreement(meta *parser.RecordingMetadata, embedded *embeddedRecording, result *matcher.MatchResult, ec map[int][]annict.Episode) error {
	epg := embedded.metadata
	resultLabel, ok := matcher.MatchResultEpisodeLabel(result)
	if !ok {
		return fmt.Errorf("embedded episode has no verifiable public label")
	}
	if epg.EpisodeLabel != "" || meta.EpisodeLabel != "" {
		if matcher.MetadataEpisodeLabel(epg) != matcher.MetadataEpisodeLabel(meta) {
			return fmt.Errorf("embedded episode conflicts with the filename")
		}
	}
	if epg.EpisodeNumber > 0 || epg.EpisodeLabel != "" {
		if matcher.MetadataEpisodeLabel(epg) != resultLabel {
			return fmt.Errorf("embedded episode %s does not match Annict episode %s", matcher.MetadataEpisodeLabel(epg), resultLabel)
		}
	} else if meta.EpisodeNumber > 0 || meta.EpisodeLabel != "" {
		if matcher.MetadataEpisodeLabel(meta) != resultLabel {
			return fmt.Errorf("filename episode does not match the Annict selection")
		}
	} else {
		return fmt.Errorf("embedded programme has no episode number to verify")
	}
	if epg.Subtitle != "" && result.Episode.Title != "" {
		if !matcher.SubtitleEquivalentForVerification(result.Episode.Title, epg.Subtitle) {
			return fmt.Errorf("embedded subtitle conflicts with Annict")
		}
	}
	if meta.Subtitle != "" && result.Episode.Title != "" {
		if !matcher.SubtitleEquivalentForVerification(result.Episode.Title, meta.Subtitle) {
			return fmt.Errorf("filename subtitle conflicts with Annict")
		}
	}
	if meta.Subtitle != "" && result.Episode.Title == "" {
		return fmt.Errorf("filename subtitle cannot be verified because the Annict subtitle is missing")
	}
	matches := 0
	for i := range ec[result.Work.ID] {
		if matcher.EpisodeMatchesPublicLabel(&ec[result.Work.ID][i], resultLabel) {
			matches++
		}
	}
	if matches != 1 {
		return fmt.Errorf("embedded episode maps to %d Annict episodes", matches)
	}
	return nil
}

func explicitEmbeddedEpisodeLabel(episode *annict.Episode) (string, bool) {
	if label, ok := matcher.FractionalEpisodeLabel(episode); ok {
		return label, true
	}
	copy := *episode
	copy.SortNumber = 0 // A list position cannot prove an embedded episode label.
	number, ok := matcher.EpisodeNumber(&copy)
	return strconv.Itoa(number), ok && number > 0
}

func matchEmbeddedSchedule(meta *parser.RecordingMetadata, embedded *embeddedRecording, works []annict.Work, ec map[int][]annict.Episode, c *cache.Cache, runtime *processingContext) (*matcher.MatchResult, error) {
	base := matcher.MatchingWorks(meta.WorkTitle, works)
	var scheduleWorks []annict.Work
	if len(base) == 1 && normalize.NormalizeTitleForMatch(base[0].Title) == normalize.NormalizeTitleForMatch(meta.WorkTitle) {
		scheduleWorks = base
	} else {
		related := matcher.MatchingRelatedWorks(meta.WorkTitle, works)
		if len(related) == 0 {
			return nil, fmt.Errorf("embedded programme has no unique work/schedule source")
		}
		scheduleWorks = related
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
			if meta.EpisodeNumber > 0 && p.Count > 0 && p.Count != meta.EpisodeNumber {
				details = append(details, fmt.Sprintf("%q: embedded episode conflicts with the broadcast schedule", work.Title))
				conflict = true
				break
			}
			if p.Count <= 0 {
				continue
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
		episode, reason := dateinfer.ResolveUniqueWithSubtitle(meta.RecordedDate, ec[work.ID], rows, meta.Subtitle)
		if episode == nil {
			// A number-only broadcast (no schedule subtitle and no
			// filename subtitle) can still prove the episode when the
			// count names exactly one Annict episode. ResolveUnique
			// already requires subtitle agreement when subtitles exist,
			// so only accept the subtitle-free case here.
			if meta.Subtitle == "" {
				var fallback *annict.Episode
				matches := 0
				for i := range ec[work.ID] {
					if matcher.EpisodeMatchesPublicLabel(&ec[work.ID][i], strconv.Itoa(rows[0].Count)) {
						matches++
						fallback = &ec[work.ID][i]
					}
				}
				if matches == 1 && fallback.Title == "" {
					workCopy := work
					return &matcher.MatchResult{Work: &workCopy, Episode: fallback, Confidence: matcher.AutoRenameThreshold,
						Reasons: []string{"embedded channel and exact start/end times matched the broadcast schedule", fmt.Sprintf("schedule uniquely identified Annict episode %d from %d broadcast row(s)", rows[0].Count, len(rows))}}, nil
				}
			}
			details = append(details, fmt.Sprintf("%q: %s", work.Title, reason))
			continue
		}
		if !matcher.EpisodeMatchesPublicLabel(episode, strconv.Itoa(rows[0].Count)) {
			details = append(details, fmt.Sprintf("%q: schedule episode lacks a matching explicit Annict label", work.Title))
			continue
		}
		// A date-only broadcast proves an Annict episode with a subtitle
		// only when the schedule itself supplies a matching subtitle.
		// Without it, a bare count cannot corroborate the official title.
		if episode.Title != "" && meta.Subtitle == "" {
			corroborated := false
			for _, row := range rows {
				if row.Subtitle != "" && matcher.SubtitleEquivalentForVerification(episode.Title, row.Subtitle) {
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
		resolved = append(resolved, scheduleResolution{work: workCopy, episode: episode, reason: reason})
	}
	if len(resolved) != 1 {
		if len(details) > 0 {
			return nil, fmt.Errorf("embedded broadcast schedule is unverified: %s", strings.Join(details, "; "))
		}
		return nil, fmt.Errorf("embedded broadcast schedule is unverified: schedule resolved %d works", len(resolved))
	}
	match := resolved[0]
	return &matcher.MatchResult{Work: &match.work, Episode: match.episode, Confidence: matcher.AutoRenameThreshold,
		Reasons: []string{"embedded channel and exact start/end times matched the broadcast schedule", match.reason}}, nil
}

// resolveEmbeddedChannelID maps a TS channel name to a Syobocal channel,
// tolerating a trailing broadcast-slot digit (for example BS朝日1 for BS朝日)
// that Syobocal omits. An exact match is preferred; the digit-stripped alias
// is only used when the exact name maps to nothing and the alias maps to
// exactly one channel, so distinct channels are never conflated.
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

// broadcastSlotAlias strips a single trailing slot digit ("1", "2", …) when
// it follows a non-digit, turning "BS朝日1" into "BS朝日" while leaving names
// whose trailing digits are significant ("BS11", "TBS1" handled by exact
// match first) untouched.
func broadcastSlotAlias(name string) string {
	runes := []rune(strings.TrimSpace(name))
	if len(runes) < 2 {
		return ""
	}
	last := runes[len(runes)-1]
	if last < '0' || last > '9' {
		return ""
	}
	prev := runes[len(runes)-2]
	if prev >= '0' && prev <= '9' {
		return ""
	}
	// Full-width digits are already folded by channelNameKey's NFKC, but the
	// raw TS name may still carry them; handle both.
	return string(runes[:len(runes)-1])
}
