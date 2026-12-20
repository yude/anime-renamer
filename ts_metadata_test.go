package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yude/anime-renamer/internal/annict"
	"github.com/yude/anime-renamer/internal/cache"
	"github.com/yude/anime-renamer/internal/matcher"
	"github.com/yude/anime-renamer/internal/parser"
	"github.com/yude/anime-renamer/internal/syobocal"
	"github.com/yude/anime-renamer/internal/tsmeta"
)

func embeddedFixture() *tsmeta.Broadcast {
	start := time.Date(2026, 11, 12, 0, 30, 0, 0, time.FixedZone("JST", 9*60*60))
	return &tsmeta.Broadcast{NetworkID: 4, TransportID: 0x40d0, ServiceID: 141, EventID: 10,
		Name: "作品 第6話「秘密」", Channel: "BS日テレ", StartedAt: start, EndedAt: start.Add(30 * time.Minute)}
}

func TestMergeEmbeddedRecordingRejectsConflicts(t *testing.T) {
	for _, test := range []struct {
		name, file, title, description string
		wantErr                        bool
	}{
		{name: "missing episode and subtitle", file: "作品 (20261112).m2ts"},
		{name: "missing date", file: "作品 第6話「秘密」.ts"},
		{name: "matching complete name", file: "作品 第6話「秘密」 (20261112).m2ts"},
		{name: "unquoted broadcast subtitle", file: "作品 (20261112).m2ts", title: "作品 第6話 秘密"},
		{name: "explicit description header", file: "作品 (20261112).m2ts", title: "作品", description: "#6「秘密」\n第7話もお楽しみに"},
		{name: "bare description header retains name subtitle", file: "作品 (20261112).m2ts", description: "#6"},
		{name: "wrong work", file: "別作品 (20261112).m2ts", wantErr: true},
		{name: "wrong season", file: "作品 Season2 (20261112).m2ts", wantErr: true},
		{name: "wrong episode", file: "作品 第7話 (20261112).m2ts", wantErr: true},
		{name: "wrong subtitle", file: "作品 第6話「別の話」 (20261112).m2ts", wantErr: true},
		{name: "wrong date", file: "作品 (20261111).m2ts", wantErr: true},
		{name: "integer versus fraction", file: "作品 #6.5 (20261112).m2ts", wantErr: true},
		{name: "description contradicts name number", file: "作品 (20261112).m2ts", description: "#7「秘密」", wantErr: true},
		{name: "description contradicts name subtitle", file: "作品 (20261112).m2ts", description: "#6「別の話」", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			meta, err := parser.ParseFilename(test.file)
			if err != nil {
				t.Fatal(err)
			}
			b := embeddedFixture()
			if test.title != "" {
				b.Name = test.title
			}
			b.Description = test.description
			got, _, err := mergeEmbeddedRecording(meta, b)
			if test.wantErr {
				if err == nil {
					t.Fatalf("conflicting evidence accepted: %+v", got)
				}
			} else if err != nil || got.EpisodeNumber != 6 || got.Subtitle != "秘密" || got.RecordedDate.Format("20060102") != "20261112" {
				t.Fatalf("merge = %+v, %v", got, err)
			}
		})
	}
}

type embeddedScheduleFixture struct {
	programs []syobocal.Program
	channels []syobocal.Channel
	err      error
}

func (s embeddedScheduleFixture) GetPrograms(_ int, _ time.Time) ([]syobocal.Program, error) {
	return s.programs, s.err
}

func (s embeddedScheduleFixture) GetChannels() ([]syobocal.Channel, error) {
	return s.channels, s.err
}

func TestEmbeddedStationAndTimeDisambiguateSchedule(t *testing.T) {
	b := embeddedFixture()
	b.Name = "作品" // No episode in EIT: station and exact interval must prove it.
	for _, test := range []string{"valid", "wrong start", "wrong end", "wrong channel", "warned", "deleted", "missing subtitle", "API error", "duplicate channels"} {
		t.Run(test, func(t *testing.T) {
			meta, _ := parser.ParseFilename("作品 (20261112).m2ts")
			meta, embedded, err := mergeEmbeddedRecording(meta, b)
			if err != nil {
				t.Fatal(err)
			}
			number := float64(6)
			works := []annict.Work{{ID: 1, Title: "作品", SyobocalTID: "100"}}
			ec := map[int][]annict.Episode{1: {{ID: 106, Number: &number, Title: "秘密"}}}
			p := syobocal.Program{ChannelID: 71, Count: 6, StartedAt: b.StartedAt, EndedAt: b.EndedAt, Subtitle: "秘密"}
			fixture := embeddedScheduleFixture{channels: []syobocal.Channel{{ID: 71, Name: "ＢＳ日テレ"}}}
			switch test {
			case "wrong start":
				p.StartedAt = p.StartedAt.Add(time.Minute)
			case "wrong end":
				p.EndedAt = p.EndedAt.Add(time.Minute)
			case "wrong channel":
				p.ChannelID = 99
			case "warned":
				p.Warn = true
			case "deleted":
				p.Deleted = true
			case "missing subtitle":
				p.Subtitle = ""
			case "API error":
				fixture.err = errors.New("unavailable")
			case "duplicate channels":
				fixture.channels = append(fixture.channels, syobocal.Channel{ID: 72, Name: "BS日テレ"})
			}
			fixture.programs = []syobocal.Program{p, {ChannelID: 163, Count: 5, StartedAt: b.StartedAt, EndedAt: b.EndedAt, Subtitle: "別局の話"}}
			result, err := matchEmbeddedSchedule(meta, embedded, works, ec, cache.NewDisabled(t.TempDir()), &processingContext{syobocalClient: fixture})
			if test == "valid" {
				if err != nil || result.Episode.ID != 106 {
					t.Fatalf("match = %+v, %v", result, err)
				}
			} else if err == nil {
				t.Fatalf("unverified broadcast accepted: %+v", result)
			}
		})
	}
}

func TestProcessEmbeddedMetadataAndFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			fmt.Fprint(w, `{"data":{"searchWorks":{"edges":[{"node":{"annictId":1,"title":"作品","syobocalTid":100,"episodesCount":1,"episodes":{"edges":[{"node":{"annictId":106,"number":6,"title":"秘密"}}]}}}]}}}`)
		} else {
			fmt.Fprint(w, `{"programs":[]}`)
		}
	}))
	defer server.Close()
	for _, test := range []struct {
		name, filename string
		readErr        error
		disabled       bool
		wantOK         bool
	}{
		{name: "enriches date-only m2ts", filename: "作品 (20261112).m2ts", wantOK: true},
		{name: "enriches missing date ts", filename: "作品 第6話.ts", wantOK: true},
		{name: "conflicting episode stops", filename: "作品 第7話 (20261112).m2ts"},
		{name: "conflicting subtitle stops", filename: "作品 第6話「別の話」 (20261112).m2ts"},
		{name: "unquoted conflicting subtitle stops", filename: "作品 第6話 別の話 (20261112).m2ts"},
		{name: "ambiguous programme stops", filename: "作品 第6話「秘密」 (20261112).m2ts", readErr: tsmeta.ErrAmbiguous},
		{name: "missing SI retains old match", filename: "作品 第6話「秘密」 (20261112).m2ts", readErr: tsmeta.ErrUnavailable, wantOK: true},
		{name: "mp4 never probed", filename: "作品 第6話「秘密」 (20261112).mp4", readErr: tsmeta.ErrAmbiguous, wantOK: true},
		{name: "disabled retains old match", filename: "作品 第6話「秘密」 (20261112).m2ts", disabled: true, wantOK: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, test.filename)
			if err := os.WriteFile(file, []byte("recording"), 0o644); err != nil {
				t.Fatal(err)
			}
			reader := func(_ string) (*tsmeta.Broadcast, error) {
				if filepath.Ext(file) == ".mp4" {
					t.Fatal("probed a non-TS recording")
				}
				return embeddedFixture(), test.readErr
			}
			if test.disabled {
				reader = nil
			}
			result := processFile(file, annict.NewClientWithURLs("token", server.URL, server.URL+"/graphql"), cache.NewDisabled(dir),
				make(map[string][]annict.Work), make(map[int][]annict.Episode), make(map[programsCacheKey][]annict.Program), make(map[string]string), true, false, matcher.AutoRenameThreshold, "",
				&processingContext{tsMetadataReader: reader})
			if test.wantOK {
				if result.Error != nil || result.SkipReason != "" || !result.Previewed || result.EpisodeNum != 6 {
					t.Fatalf("processFile() = %+v", result)
				}
			} else if result.Error != nil || result.SkipReason == "" || result.Previewed {
				t.Fatalf("processFile() = %+v, want safe skip", result)
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "recording" {
				t.Fatal("source was changed in dry-run")
			}
		})
	}
}

func TestEmbeddedEpisodeRequiresExplicitUniqueAnnictIdentity(t *testing.T) {
	for _, test := range []string{"valid", "fractional", "wrong Annict subtitle", "empty Annict subtitle", "duplicate labels", "sort ordinal", "cour offset"} {
		t.Run(test, func(t *testing.T) {
			b := embeddedFixture()
			number := float64(6)
			episode := annict.Episode{ID: 106, Number: &number, Title: "秘密"}
			if test == "fractional" {
				b.Name = "作品 #6.5「秘密」"
				episode.NumberText = "第6.5話"
			}
			if test == "wrong Annict subtitle" {
				episode.Title = "別の話"
			}
			if test == "empty Annict subtitle" {
				episode.Title = ""
			}
			if test == "sort ordinal" {
				episode.Number, episode.SortNumber = nil, 6
			}
			if test == "cour offset" {
				number = 1
			}
			meta, _ := parser.ParseFilename("作品 (20261112).m2ts")
			meta, embedded, err := mergeEmbeddedRecording(meta, b)
			if err != nil {
				t.Fatal(err)
			}
			work := annict.Work{ID: 1, Title: "作品"}
			ec := map[int][]annict.Episode{1: {episode}}
			if test == "duplicate labels" {
				duplicate := episode
				duplicate.ID++
				ec[1] = append(ec[1], duplicate)
			}
			result := &matcher.MatchResult{Work: &work, Episode: &episode, OutputEpisodeNumber: 6}
			if test == "fractional" {
				result.OutputEpisodeNumber, result.OutputEpisodeLabel = 0, "6.5"
			}
			err = verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, ec, cache.NewDisabled(t.TempDir()), nil)
			if (test == "valid" || test == "fractional") != (err == nil) {
				t.Fatalf("verifyEmbeddedMatch() = %v", err)
			}
		})
	}
}

func TestVerifyEmbeddedDirectAgreementRequiresThreeWayMatch(t *testing.T) {
	num6 := float64(6)
	work := annict.Work{ID: 1, Title: "作品"}
	ep := annict.Episode{ID: 106, Number: &num6, Title: "秘密"}

	t.Run("three-way agreement without subtitle succeeds", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "作品 第6話"
		fileMeta, err := parser.ParseBroadcastFilename("作品 第6話 (20261112).m2ts")
		if err != nil {
			t.Fatal(err)
		}
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		result := &matcher.MatchResult{Work: &work, Episode: &ep, OutputEpisodeNumber: 6}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, map[int][]annict.Episode{1: {ep}}, cache.NewDisabled(t.TempDir()), nil); err != nil {
			t.Fatalf("verifyEmbeddedMatch() = %v, want nil", err)
		}
	})

	t.Run("duplicate Annict episodes with same label rejected", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "作品 第6話"
		fileMeta, _ := parser.ParseBroadcastFilename("作品 第6話 (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		dup := ep
		dup.ID++
		result := &matcher.MatchResult{Work: &work, Episode: &ep, OutputEpisodeNumber: 6}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, map[int][]annict.Episode{1: {ep, dup}}, cache.NewDisabled(t.TempDir()), nil); err == nil {
			t.Fatal("duplicate Annict episodes accepted")
		}
	})

	t.Run("EIT without episode number cannot bypass schedule check", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "作品"
		fileMeta, _ := parser.ParseBroadcastFilename("作品 第6話 (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		result := &matcher.MatchResult{Work: &work, Episode: &ep, OutputEpisodeNumber: 6}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, map[int][]annict.Episode{1: {ep}}, cache.NewDisabled(t.TempDir()), nil); err == nil {
			t.Fatal("missing EIT episode number bypassed schedule verification")
		}
	})

	t.Run("filename without episode number cannot use bare EIT episode", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "作品 第6話"
		fileMeta, _ := parser.ParseBroadcastFilename("作品 (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		result := &matcher.MatchResult{Work: &work, Episode: &ep, OutputEpisodeNumber: 6}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, map[int][]annict.Episode{1: {ep}}, cache.NewDisabled(t.TempDir()), nil); err == nil {
			t.Fatal("bare EIT episode without filename number bypassed schedule verification")
		}
	})

	t.Run("selected episode must own the matched public label ID", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "作品 第6話"
		fileMeta, _ := parser.ParseBroadcastFilename("作品 第6話 (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		sortOnly := annict.Episode{ID: 999, SortNumber: 6, Title: "別の話"}
		result := &matcher.MatchResult{Work: &work, Episode: &sortOnly, OutputEpisodeNumber: 6}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, map[int][]annict.Episode{1: {ep, sortOnly}}, cache.NewDisabled(t.TempDir()), nil); err == nil {
			t.Fatal("mismatched episode ID accepted by direct agreement")
		}
	})
}

func TestVerifyEmbeddedMatchRelatedContinuation(t *testing.T) {
	num1 := float64(1)
	num7 := float64(7)
	work1 := annict.Work{ID: 1, Title: "薬屋のひとりごと", EpisodesCount: 1}
	work2 := annict.Work{ID: 2, Title: "薬屋のひとりごと 第2期", EpisodesCount: 1}
	ep1 := annict.Episode{ID: 101, Number: &num1, Title: "猫猫"}
	ep55 := annict.Episode{ID: 255, Number: &num7, NumberText: "第55話", Title: "賭け"}

	t.Run("unique continuation episode with continuous NumberText succeeds", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "薬屋のひとりごと 第55話「賭け」"
		fileMeta, _ := parser.ParseBroadcastFilename("薬屋のひとりごと 第55話 賭け (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		result := &matcher.MatchResult{Work: &work2, Episode: &ep55, OutputEpisodeNumber: 55}
		ec := map[int][]annict.Episode{1: {ep1}, 2: {ep55}}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work1, work2}, ec, cache.NewDisabled(t.TempDir()), nil); err != nil {
			t.Fatalf("verifyEmbeddedMatch() = %v, want nil", err)
		}
	})

	t.Run("date-only filename enriched by EIT succeeds for unique continuation", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "薬屋のひとりごと 第55話「賭け」"
		fileMeta, _ := parser.ParseBroadcastFilename("薬屋のひとりごと (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		result := &matcher.MatchResult{Work: &work2, Episode: &ep55, OutputEpisodeNumber: 55}
		ec := map[int][]annict.Episode{1: {ep1}, 2: {ep55}}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work1, work2}, ec, cache.NewDisabled(t.TempDir()), nil); err != nil {
			t.Fatalf("verifyEmbeddedMatch() = %v, want nil", err)
		}
	})

	t.Run("related work with empty subtitle on same episode label is rejected as ambiguous", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "薬屋のひとりごと 第55話「賭け」"
		fileMeta, _ := parser.ParseBroadcastFilename("薬屋のひとりごと 第55話 賭け (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		num55 := float64(55)
		ambiguousBase := annict.Episode{ID: 155, Number: &num55, Title: ""}
		result := &matcher.MatchResult{Work: &work2, Episode: &ep55, OutputEpisodeNumber: 55}
		ec := map[int][]annict.Episode{1: {ambiguousBase}, 2: {ep55}}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work1, work2}, ec, cache.NewDisabled(t.TempDir()), nil); err == nil {
			t.Fatal("related work with untitled conflicting episode was accepted")
		}
	})

	t.Run("substring-only fallback work without exact base title is rejected", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "作品 第6話「秘密」"
		fileMeta, _ := parser.ParseBroadcastFilename("作品 第6話「秘密」 (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		num6 := float64(6)
		spinoff := annict.Work{ID: 9, Title: "作品外伝"}
		ep := annict.Episode{ID: 906, Number: &num6, Title: "秘密"}
		result := &matcher.MatchResult{Work: &spinoff, Episode: &ep, OutputEpisodeNumber: 6}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{spinoff}, map[int][]annict.Episode{9: {ep}}, cache.NewDisabled(t.TempDir()), nil); err == nil {
			t.Fatal("substring-only work without exact base title was accepted")
		}
	})
}

func TestVerifyEmbeddedMatchSubtitleEquivalence(t *testing.T) {
	num11 := float64(11)
	work := annict.Work{ID: 1, Title: "真･侍伝 YAIBA"}
	for _, tc := range []struct {
		name, annictTitle, epgSubtitle string
		wantOK                         bool
	}{
		{name: "full-width space and case", annictTitle: "雷神剣 vs 風神剣", epgSubtitle: "雷神剣\u3000VS\u3000風神剣", wantOK: true},
		{name: "km and katakana unit", annictTitle: "時速40,320キロ", epgSubtitle: "時速40,320km", wantOK: true},
		{name: "composite part match", annictTitle: "こまろと動物園／ありすいんノーブラんど", epgSubtitle: "こまろと動物園", wantOK: true},
		{name: "different subtitle", annictTitle: "雷神剣 vs 風神剣", epgSubtitle: "全く別の話", wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := embeddedFixture()
			b.Name = fmt.Sprintf("真・侍伝 YAIBA 第11話「%s」", tc.epgSubtitle)
			fileMeta, _ := parser.ParseBroadcastFilename("真・侍伝 YAIBA (20261112).m2ts")
			meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
			if err != nil {
				t.Fatal(err)
			}
			ep := annict.Episode{ID: 111, Number: &num11, Title: tc.annictTitle}
			result := &matcher.MatchResult{Work: &work, Episode: &ep, OutputEpisodeNumber: 11}
			err = verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, map[int][]annict.Episode{1: {ep}}, cache.NewDisabled(t.TempDir()), nil)
			if tc.wantOK != (err == nil) {
				t.Fatalf("verifyEmbeddedMatch() = %v, wantOK=%v", err, tc.wantOK)
			}
		})
	}
}

func TestResolveEmbeddedChannelID(t *testing.T) {
	channels := []syobocal.Channel{
		{ID: 10, Name: "BS朝日"},
		{ID: 11, Name: "BS11"},
		{ID: 12, Name: "TOKYO MX"},
		{ID: 13, Name: "TBS1"},
	}
	for _, tc := range []struct {
		name      string
		wantID    int
		wantCount int
	}{
		{name: "BS朝日", wantID: 10, wantCount: 1},
		{name: "BS朝日1", wantID: 10, wantCount: 1},
		{name: "ＢＳ朝日１", wantID: 10, wantCount: 1},
		{name: "BS朝日2", wantID: 0, wantCount: 0},
		{name: "TOKYO MX1", wantID: 12, wantCount: 1},
		{name: "TOKYO MX2", wantID: 0, wantCount: 0},
		{name: "BS11", wantID: 11, wantCount: 1},
		{name: "TBS1", wantID: 13, wantCount: 1},
	} {
		id, count := resolveEmbeddedChannelID(channels, tc.name)
		if id != tc.wantID || count != tc.wantCount {
			t.Errorf("resolveEmbeddedChannelID(%q) = (%d, %d), want (%d, %d)", tc.name, id, count, tc.wantID, tc.wantCount)
		}
	}
}

func TestMatchEmbeddedScheduleRelatedAndSafety(t *testing.T) {
	b := embeddedFixture()
	b.Name = "作品"
	b.Channel = "BS朝日1"
	fileMeta, _ := parser.ParseBroadcastFilename("作品 (20261112).m2ts")
	meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("resolves continuation work via schedule with continuous NumberText", func(t *testing.T) {
		num1 := float64(1)
		num7 := float64(7)
		works := []annict.Work{
			{ID: 1, Title: "作品", SyobocalTID: "100"},
			{ID: 2, Title: "作品 第2期", SyobocalTID: "200"},
		}
		ec := map[int][]annict.Episode{
			1: {{ID: 101, Number: &num1, Title: "第1期"}},
			2: {{ID: 255, Number: &num7, NumberText: "第55話", Title: "賭け"}},
		}
		fixture := &perTIDScheduleFixture{
			channels: []syobocal.Channel{{ID: 71, Name: "BS朝日"}},
			byTID: map[int][]syobocal.Program{
				100: {},
				200: {{ChannelID: 71, Count: 55, StartedAt: b.StartedAt, EndedAt: b.EndedAt, Subtitle: "賭け"}},
			},
		}
		got, err := matchEmbeddedSchedule(meta, embedded, works, ec, cache.NewDisabled(t.TempDir()), &processingContext{syobocalClient: fixture})
		if err != nil || got.Work.ID != 2 || got.Episode.ID != 255 || got.OutputEpisodeNumber != 55 {
			t.Fatalf("matchEmbeddedSchedule() = %+v, %v", got, err)
		}
	})

	t.Run("allows untitled Annict episode with number-only schedule row", func(t *testing.T) {
		num61 := float64(61)
		works := []annict.Work{{ID: 1, Title: "作品", SyobocalTID: "100"}}
		ec := map[int][]annict.Episode{1: {{ID: 161, Number: &num61, Title: ""}}}
		fixture := embeddedScheduleFixture{
			channels: []syobocal.Channel{{ID: 71, Name: "BS朝日"}},
			programs: []syobocal.Program{{ChannelID: 71, Count: 61, StartedAt: b.StartedAt, EndedAt: b.EndedAt}},
		}
		got, err := matchEmbeddedSchedule(meta, embedded, works, ec, cache.NewDisabled(t.TempDir()), &processingContext{syobocalClient: fixture})
		if err != nil || got.Episode.ID != 161 {
			t.Fatalf("matchEmbeddedSchedule() = %+v, %v", got, err)
		}
	})

	t.Run("rejects conflicting counts in same broadcast slot", func(t *testing.T) {
		num6 := float64(6)
		works := []annict.Work{{ID: 1, Title: "作品", SyobocalTID: "100"}}
		ec := map[int][]annict.Episode{1: {{ID: 106, Number: &num6, Title: ""}}}
		fixture := embeddedScheduleFixture{
			channels: []syobocal.Channel{{ID: 71, Name: "BS朝日"}},
			programs: []syobocal.Program{
				{ChannelID: 71, Count: 6, StartedAt: b.StartedAt, EndedAt: b.EndedAt},
				{ChannelID: 71, Count: 7, StartedAt: b.StartedAt, EndedAt: b.EndedAt},
			},
		}
		if got, err := matchEmbeddedSchedule(meta, embedded, works, ec, cache.NewDisabled(t.TempDir()), &processingContext{syobocalClient: fixture}); err == nil {
			t.Fatalf("conflicting counts accepted: %+v", got)
		}
	})

	t.Run("rejects when multiple related works resolve for the same slot", func(t *testing.T) {
		num6 := float64(6)
		works := []annict.Work{
			{ID: 1, Title: "作品", SyobocalTID: "100"},
			{ID: 2, Title: "作品 第2期", SyobocalTID: "200"},
		}
		ec := map[int][]annict.Episode{
			1: {{ID: 106, Number: &num6, Title: ""}},
			2: {{ID: 206, Number: &num6, Title: ""}},
		}
		fixture := &perTIDScheduleFixture{
			channels: []syobocal.Channel{{ID: 71, Name: "BS朝日"}},
			byTID: map[int][]syobocal.Program{
				100: {{ChannelID: 71, Count: 6, StartedAt: b.StartedAt, EndedAt: b.EndedAt}},
				200: {{ChannelID: 71, Count: 6, StartedAt: b.StartedAt, EndedAt: b.EndedAt}},
			},
		}
		if got, err := matchEmbeddedSchedule(meta, embedded, works, ec, cache.NewDisabled(t.TempDir()), &processingContext{syobocalClient: fixture}); err == nil {
			t.Fatalf("ambiguous related works accepted: %+v", got)
		}
	})
}

type perTIDScheduleFixture struct {
	byTID    map[int][]syobocal.Program
	channels []syobocal.Channel
}

func (s *perTIDScheduleFixture) GetPrograms(tid int, _ time.Time) ([]syobocal.Program, error) {
	return s.byTID[tid], nil
}

func (s *perTIDScheduleFixture) GetChannels() ([]syobocal.Channel, error) {
	return s.channels, nil
}

func TestMergeEmbeddedRecordingContinuationAndWaveDashQualifier(t *testing.T) {
	t.Run("already renamed continuation file matches base EIT when episode and subtitle agree", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "刃牙道 第24話「絶技」"
		fileMeta, err := parser.ParseBroadcastFilename("刃牙道 第2クール #24 「絶技」.m2ts")
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatalf("mergeEmbeddedRecording() error = %v", err)
		}
		if got.WorkTitle != "刃牙道 第2クール" || got.EpisodeNumber != 24 || got.Subtitle != "絶技" {
			t.Fatalf("merge = %+v", got)
		}
	})

	t.Run("continuation file with different subtitle is still rejected", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "刃牙道 第24話「別の話」"
		fileMeta, _ := parser.ParseBroadcastFilename("刃牙道 第2クール #24 「絶技」.m2ts")
		if got, _, err := mergeEmbeddedRecording(fileMeta, b); err == nil {
			t.Fatalf("conflicting continuation accepted: %+v", got)
		}
	})

	t.Run("EIT description wave-dash work qualifier enriches filename and programme title", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "異世界でチート能力を手にした俺は、現実世界をも無双する"
		b.Description = "～レベルアップは人生を変えた～ 第1話「異世界へ」\nあらすじ"
		fileMeta, err := parser.ParseBroadcastFilename("異世界でチート能力を手にした俺は、現実世界をも無双する (20261112).m2ts")
		if err != nil {
			t.Fatal(err)
		}
		got, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatalf("mergeEmbeddedRecording() error = %v", err)
		}
		wantTitle := "異世界でチート能力を手にした俺は、現実世界をも無双する ～レベルアップは人生を変えた～"
		if got.WorkTitle != wantTitle || embedded.metadata.WorkTitle != wantTitle || got.EpisodeNumber != 1 || got.Subtitle != "異世界へ" {
			t.Fatalf("merge = %+v, epg = %+v", got, embedded.metadata)
		}
	})
	t.Run("selection broadcast final marker unwraps title when EIT supplies explicit episode and subtitle", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "「作品」セレクション放送[終]"
		b.Description = "第13話「会いたい」\nあらすじ"
		fileMeta, err := parser.ParseBroadcastFilename("「作品」セレクション放送[終] (20261112).m2ts")
		if err != nil {
			t.Fatal(err)
		}
		got, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatalf("mergeEmbeddedRecording() error = %v", err)
		}
		if got.WorkTitle != "作品" || embedded.metadata.WorkTitle != "作品" || got.EpisodeNumber != 13 || got.Subtitle != "会いたい" || got.FinalEpisode {
			t.Fatalf("merge = %+v, epg = %+v", got, embedded.metadata)
		}
	})
}

func TestVerifyEmbeddedMatchAllowsUnavailableAnnictSubtitleOnThreeWayAgreement(t *testing.T) {
	num11 := float64(11)
	work := annict.Work{ID: 1, Title: "生徒会にも穴はある！"}
	ep := annict.Episode{ID: 111, Number: &num11, Title: ""}

	t.Run("filename and EIT agree on integer episode and subtitle while Annict subtitle is empty", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "生徒会にも穴はある! #11「夏の海旅行!」"
		fileMeta, err := parser.ParseBroadcastFilename("生徒会にも穴はある! #11「夏の海旅行!」 (20261112).m2ts")
		if err != nil {
			t.Fatal(err)
		}
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		result := &matcher.MatchResult{Work: &work, Episode: &ep, OutputEpisodeNumber: 11, FileSubtitle: "夏の海旅行!"}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, map[int][]annict.Episode{1: {ep}}, cache.NewDisabled(t.TempDir()), nil); err != nil {
			t.Fatalf("verifyEmbeddedMatch() = %v, want nil", err)
		}
	})

	t.Run("date-only filename without subtitle still fails when Annict subtitle is empty", func(t *testing.T) {
		b := embeddedFixture()
		b.Name = "生徒会にも穴はある! #11「夏の海旅行!」"
		fileMeta, _ := parser.ParseBroadcastFilename("生徒会にも穴はある! (20261112).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		result := &matcher.MatchResult{Work: &work, Episode: &ep, OutputEpisodeNumber: 11}
		if err := verifyEmbeddedMatch(meta, embedded, result, []annict.Work{work}, map[int][]annict.Episode{1: {ep}}, cache.NewDisabled(t.TempDir()), nil); err == nil {
			t.Fatal("empty Annict subtitle accepted without filename episode/subtitle agreement")
		}
	})
}

func TestMatchEmbeddedFractionalSpecial(t *testing.T) {
	start := time.Date(2026, 11, 23, 1, 0, 0, 0, time.FixedZone("JST", 9*60*60))
	end := start.Add(5 * time.Minute)
	num6 := float64(6)
	num7 := float64(7)
	work := annict.Work{ID: 17071, Title: "作品", SyobocalTID: "8067"}
	regular := annict.Episode{ID: 106, Number: &num6, NumberText: "第6話", SortNumber: 600, Title: "本編"}
	special := annict.Episode{ID: 199, Number: &num6, NumberText: "特番", SortNumber: 650, Title: "総集編"}
	channels := []syobocal.Channel{{ID: 128, Name: "BS11イレブン"}}

	t.Run("resolves fractional special from TS extended content and Syobocal wrapped subtitle", func(t *testing.T) {
		b := &tsmeta.Broadcast{
			NetworkID: 4, TransportID: 1, ServiceID: 211, EventID: 10,
			Channel: "BS11イレブン", Name: "作品", Description: "番組紹介",
			Extended:  "◇今回の番組内容\n#6.5",
			StartedAt: start, EndedAt: end,
		}
		fileMeta, err := parser.ParseBroadcastFilename("作品 (20261123).m2ts")
		if err != nil {
			t.Fatal(err)
		}
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		fixture := embeddedScheduleFixture{
			channels: channels,
			programs: []syobocal.Program{{
				ChannelID: 128, Count: 0, StartedAt: start, EndedAt: end,
				ProgramSubTitle: "^特番『作品』総集編",
			}},
		}
		ec := map[int][]annict.Episode{work.ID: {regular, special}}
		rt := &processingContext{syobocalClient: fixture}
		got, err := matchEmbeddedFractionalSpecial(meta, embedded, []annict.Work{work}, ec, cache.NewDisabled(t.TempDir()), rt)
		if err != nil || got.RecordingEpisode == nil || got.RecordingEpisode.Label != "6.5" || got.RecordingEpisode.Subtitle != "総集編" {
			t.Fatalf("matchEmbeddedFractionalSpecial() = %+v, %v", got, err)
		}
		if err := verifyEmbeddedMatch(meta, embedded, got, []annict.Work{work}, ec, cache.NewDisabled(t.TempDir()), rt); err != nil {
			t.Fatalf("verifyEmbeddedMatch() = %v, want nil", err)
		}
	})

	t.Run("resolves fractional special from filename and EIT label with exact Syobocal subtitle", func(t *testing.T) {
		b := &tsmeta.Broadcast{
			NetworkID: 4, TransportID: 1, ServiceID: 211, EventID: 11,
			Channel: "BS11イレブン", Name: "作品 #7.5", Description: "番組紹介",
			StartedAt: start, EndedAt: end,
		}
		fileMeta, _ := parser.ParseBroadcastFilename("作品 #7．5 (20261123).m2ts")
		meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
		if err != nil {
			t.Fatal(err)
		}
		special7 := annict.Episode{ID: 299, Number: &num7, NumberText: "特番", SortNumber: 800, Title: "総集編"}
		fixture := embeddedScheduleFixture{
			channels: channels,
			programs: []syobocal.Program{{
				ChannelID: 128, Count: 0, StartedAt: start, EndedAt: end,
				ProgramSubTitle: "総集編",
			}},
		}
		got, err := matchEmbeddedFractionalSpecial(meta, embedded, []annict.Work{work}, map[int][]annict.Episode{work.ID: {special7}}, cache.NewDisabled(t.TempDir()), &processingContext{syobocalClient: fixture})
		if err != nil || got.RecordingEpisode == nil || got.RecordingEpisode.Label != "7.5" || got.RecordingEpisode.Subtitle != "総集編" {
			t.Fatalf("matchEmbeddedFractionalSpecial() = %+v, %v", got, err)
		}
	})

	for _, tc := range []struct {
		name     string
		prog     syobocal.Program
		episodes []annict.Episode
	}{
		{
			name:     "warned row rejected",
			prog:     syobocal.Program{ChannelID: 128, Count: 0, StartedAt: start, EndedAt: end, Warn: true, ProgramSubTitle: "総集編"},
			episodes: []annict.Episode{regular, special},
		},
		{
			name:     "regular count row rejected",
			prog:     syobocal.Program{ChannelID: 128, Count: 6, StartedAt: start, EndedAt: end, ProgramSubTitle: "総集編"},
			episodes: []annict.Episode{regular, special},
		},
		{
			name:     "empty schedule subtitle rejected",
			prog:     syobocal.Program{ChannelID: 128, Count: 0, StartedAt: start, EndedAt: end},
			episodes: []annict.Episode{regular, special},
		},
		{
			name:     "conflicting schedule subtitle rejected",
			prog:     syobocal.Program{ChannelID: 128, Count: 0, StartedAt: start, EndedAt: end, ProgramSubTitle: "^特番『作品』オーディオコメンタリー"},
			episodes: []annict.Episode{regular, special},
		},
		{
			name:     "wrong base episode position rejected",
			prog:     syobocal.Program{ChannelID: 128, Count: 0, StartedAt: start, EndedAt: end, ProgramSubTitle: "総集編"},
			episodes: []annict.Episode{{ID: 199, Number: &num7, NumberText: "特番", Title: "総集編"}},
		},
		{
			name:     "duplicate matching Annict specials rejected",
			prog:     syobocal.Program{ChannelID: 128, Count: 0, StartedAt: start, EndedAt: end, ProgramSubTitle: "総集編"},
			episodes: []annict.Episode{special, {ID: 200, Number: &num6, NumberText: "特番", Title: "総集編"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &tsmeta.Broadcast{
				NetworkID: 4, TransportID: 1, ServiceID: 211, EventID: 10,
				Channel: "BS11イレブン", Name: "作品", Extended: "◇今回の番組内容\n#6.5",
				StartedAt: start, EndedAt: end,
			}
			fileMeta, _ := parser.ParseBroadcastFilename("作品 (20261123).m2ts")
			meta, embedded, err := mergeEmbeddedRecording(fileMeta, b)
			if err != nil {
				t.Fatal(err)
			}
			fixture := embeddedScheduleFixture{channels: channels, programs: []syobocal.Program{tc.prog}}
			if got, err := matchEmbeddedFractionalSpecial(meta, embedded, []annict.Work{work}, map[int][]annict.Episode{work.ID: tc.episodes}, cache.NewDisabled(t.TempDir()), &processingContext{syobocalClient: fixture}); err == nil {
				t.Fatalf("unsafe fractional special accepted: %+v", got)
			}
		})
	}
}
