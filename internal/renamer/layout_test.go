package renamer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/yude/anime-renamer/internal/annict"
	"github.com/yude/anime-renamer/internal/matcher"
)

func flatLayoutMatch() *matcher.MatchResult {
	return &matcher.MatchResult{
		Work:    &annict.Work{ID: 1, Title: "作品"},
		Episode: &annict.Episode{ID: 1, Number: float64Ptr(7), Title: "テスト"},
	}
}

func TestBuildPathFlatLayout(t *testing.T) {
	tests := []struct {
		name     string
		original string
		want     string
	}{
		{"moves into renamed subdirectory", "/recordings/source.mp4", "/recordings/renamed/作品 #7 「テスト」.mp4"},
		{"does not nest renamed inside renamed", "/recordings/renamed/source.mp4", "/recordings/renamed/作品 #7 「テスト」.mp4"},
		{"keeps already organized file in renamed", "/recordings/renamed/作品 #7 「テスト」.mp4", "/recordings/renamed/作品 #7 「テスト」.mp4"},
		{"moves from another folder into its renamed subdirectory", "/recordings/他/source.ts", "/recordings/他/renamed/作品 #7 「テスト」.ts"},
		{"resolves renamed duplicates against renamed directory", "/recordings/renamed/duplicate/作品 #7 「テスト」 (1).mp4", "/recordings/renamed/作品 #7 「テスト」.mp4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := BuildPath(tt.original, flatLayoutMatch(), LayoutFlat)
			if err != nil {
				t.Fatalf("BuildPath() error = %v", err)
			}
			if got != filepath.FromSlash(tt.want) {
				t.Errorf("BuildPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBuildDestinationPathFlatLayoutWithOutput(t *testing.T) {
	got, err := BuildDestinationPath("/recordings/作品/source.mp4", flatLayoutMatch(), "/out", LayoutFlat)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.FromSlash("/out/renamed/作品 #7 「テスト」.mp4"); got != want {
		t.Errorf("BuildDestinationPath() = %q, want %q", got, want)
	}

	gotNested, err := BuildDestinationPath("/recordings/source.mp4", flatLayoutMatch(), "/out/renamed", LayoutFlat)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.FromSlash("/out/renamed/作品 #7 「テスト」.mp4"); gotNested != want {
		t.Errorf("BuildDestinationPath(output=/out/renamed) = %q, want %q", gotNested, want)
	}
}

func TestRenameFlatLayoutMovesIntoRenamedDirectory(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "test.mp4")
	if err := os.WriteFile(src, []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := Rename(src, flatLayoutMatch(), false, "", LayoutFlat)
	want := filepath.Join(dir, "renamed", "作品 #7 「テスト」.mp4")
	if r.Error != nil || !r.Renamed || r.NewPath != want {
		t.Fatalf("Rename() = %+v, want %q", r, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "作品")); !os.IsNotExist(err) {
		t.Errorf("flat layout created a work directory: %v", err)
	}
	again := Rename(want, flatLayoutMatch(), false, "", LayoutFlat)
	if again.Error != nil || !again.Renamed || again.NewPath != want {
		t.Fatalf("rerun Rename() = %+v, want no-op at %q", again, want)
	}
}

func TestRenameFlatLayoutExistingDestinationUsesDuplicateDirectory(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "test.mp4")
	renamedDir := filepath.Join(dir, "renamed")
	if err := os.MkdirAll(renamedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(renamedDir, "作品 #7 「テスト」.mp4")
	for path, content := range map[string]string{src: "source", dst: "existing"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := Rename(src, flatLayoutMatch(), false, "", LayoutFlat)
	want := filepath.Join(renamedDir, "duplicate", "作品 #7 「テスト」 (1).mp4")
	if r.Error != nil || !r.Renamed || r.NewPath != want {
		t.Fatalf("Rename() = %+v, want %q", r, want)
	}
	if got, _ := os.ReadFile(dst); string(got) != "existing" {
		t.Errorf("canonical destination changed: %q", got)
	}
	again := Rename(want, flatLayoutMatch(), false, "", LayoutFlat)
	if again.Error != nil || again.NewPath != want {
		t.Fatalf("duplicate rerun Rename() = %+v, want unchanged %q", again, want)
	}
}
