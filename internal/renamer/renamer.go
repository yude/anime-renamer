package renamer

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yude/anime-renamer/internal/fileops"
	"github.com/yude/anime-renamer/internal/matcher"
)

// Portable filesystems commonly limit one path component to 255 bytes. Keep
// generated recording names within that boundary; in particular, some Annict
// episode titles are substantially longer than the source recording name.
const maxFilenameBytes = 255

// pathSanitizer replaces characters that are illegal in file or directory
// names on Windows, macOS, and/or Linux with visually similar full-width
// equivalents, so a work title or episode subtitle containing them (e.g. a
// literal "/" or ":") doesn't break directory creation or the rename itself.
var pathSanitizer = strings.NewReplacer(
	"/", "／",
	"\\", "＼",
	":", "：",
	"*", "＊",
	"?", "？",
	"\"", "″",
	"<", "＜",
	">", "＞",
	"|", "｜",
)

// sanitizePathComponent makes API-provided text safe to use as exactly one
// path component on every supported OS. In addition to path separators,
// Windows rejects ASCII control characters, trailing spaces/dots, and device
// names such as CON even when they have an extension.
func sanitizePathComponent(s string) string {
	s = pathSanitizer.Replace(s)
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	s = strings.TrimRightFunc(s, func(r rune) bool {
		return r == '.' || unicode.IsSpace(r)
	})

	if isWindowsReservedName(s) {
		s = "＿" + s
	}
	return s
}

func isWindowsReservedName(s string) bool {
	base := s
	if before, _, ok := strings.Cut(base, "."); ok {
		base = before
	}
	base = strings.ToUpper(strings.TrimSpace(base))
	if base == "CON" || base == "PRN" || base == "AUX" || base == "NUL" {
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		return base[3] >= '1' && base[3] <= '9'
	}
	return false
}

// RenameResult holds the result of a rename operation.
type RenameResult struct {
	OriginalPath string
	NewPath      string
	WorkTitle    string
	EpisodeNum   int
	EpisodeLabel string
	Subtitle     string
	Confidence   int
	Renamed      bool
	Previewed    bool
	SkipReason   string
	Error        error

	MetadataWritten   int
	MetadataPreviewed int
	MetadataUnchanged int
	MetadataPreserved int
}

// RenamedDirectory is the subdirectory used by LayoutFlat when --group-by-work
// is not enabled.
const RenamedDirectory = "renamed"

// Layout selects how renamed recordings are placed relative to their source
// directory (or the --output root).
type Layout int

const (
	// LayoutFlat moves renamed recordings into a flat renamed/ subdirectory:
	// <dir>/renamed/<WorkTitle> #<N> 「<Subtitle>」.<ext>
	LayoutFlat Layout = iota
	// LayoutWorkDirectory places each recording in a per-work directory:
	// <dir>/<WorkTitle>/<WorkTitle> #<N> 「<Subtitle>」.<ext>
	LayoutWorkDirectory
)

// BuildPath generates the destination path from a match result.
func BuildPath(originalPath string, result *matcher.MatchResult, layout Layout) (string, error) {
	if result == nil || result.Work == nil || (result.Episode == nil && result.RecordingEpisode == nil && !result.Standalone) {
		return "", fmt.Errorf("incomplete match result")
	}

	// The matcher must supply a verified public label. Fractional labels remain
	// decimal strings; a whole standalone movie has no episode label.
	epLabel, ok := matcher.MatchResultEpisodeLabel(result)
	if !result.Standalone && !ok {
		return "", fmt.Errorf("invalid episode number")
	}
	if result.Standalone && (strings.ToLower(result.Work.Media) != "movie" || result.Episode != nil || result.RecordingEpisode != nil || result.OutputEpisodeLabel != "" || result.OutputNumberSet || result.OutputEpisodeNumber != 0) {
		return "", fmt.Errorf("invalid standalone movie result")
	}

	// Build output path:
	//   LayoutFlat:          <dir>/renamed/<WorkTitle> #<N> 「<Subtitle>」.mp4
	//   LayoutWorkDirectory: <dir>/<WorkTitle>/<WorkTitle> #<N> 「<Subtitle>」.mp4
	workTitle := sanitizePathComponent(result.Work.Title)
	if workTitle == "" {
		return "", fmt.Errorf("work title is empty after path sanitization")
	}
	dir := filepath.Dir(originalPath)
	workDir := filepath.Join(dir, workTitle)
	if layout == LayoutFlat {
		// Place renamed recordings under renamed/ without nesting renamed/renamed
		// or renamed/duplicate/renamed on a recursive rerun.
		workDir = filepath.Join(dir, RenamedDirectory)
		if filepath.Base(dir) == RenamedDirectory {
			workDir = dir
		} else if filepath.Base(dir) == "duplicate" && filepath.Base(filepath.Dir(dir)) == RenamedDirectory {
			workDir = filepath.Dir(dir)
		}
	} else if filepath.Base(dir) == workTitle {
		// A recursive rerun sees files already placed in their work directory.
		// Treat that directory as canonical instead of nesting another copy of
		// the same title on every run.
		workDir = dir
	} else if filepath.Base(dir) == "duplicate" && filepath.Base(filepath.Dir(dir)) == workTitle {
		// Duplicate recordings live one level below the canonical work
		// directory. A recursive rerun must resolve them against that canonical
		// destination instead of creating duplicate/<work>/<work> nesting.
		workDir = filepath.Dir(dir)
	}

	// Use the file subtitle when the matcher established that Annict has no
	// usable title (including a known API placeholder).
	subtitle := ""
	if result.Episode != nil {
		subtitle = result.Episode.Title
	} else if result.RecordingEpisode != nil {
		subtitle = result.RecordingEpisode.Subtitle
	}
	if result.FileSubtitle != "" {
		subtitle = result.FileSubtitle
	}
	subtitle = sanitizePathComponent(subtitle)

	// Renaming does not transcode the recording, so preserve its container
	// extension. Keep the historical .mp4 fallback for extensionless paths.
	ext := filepath.Ext(originalPath)
	if ext == "" {
		ext = ".mp4"
	}

	if result.Standalone {
		if len(workTitle+ext) > maxFilenameBytes {
			return "", fmt.Errorf("standalone movie filename exceeds component limit")
		}
		return filepath.Join(workDir, workTitle+ext), nil
	}
	filename, err := buildLabeledFilename(workTitle, epLabel, subtitle, ext)
	if err != nil {
		return "", err
	}

	return filepath.Join(workDir, filename), nil
}

func buildLabeledFilename(workTitle, episode, subtitle, ext string) (string, error) {
	if subtitle != "" {
		prefix := fmt.Sprintf("%s #%s 「", workTitle, episode)
		suffix := "」" + ext
		remaining := maxFilenameBytes - len(prefix) - len(suffix)
		if remaining > 0 {
			subtitle = truncateUTF8WithEllipsis(subtitle, remaining)
			filename := prefix + subtitle + suffix
			if subtitle != "" && len(filename) <= maxFilenameBytes {
				return filename, nil
			}
		}
	}

	suffix := fmt.Sprintf(" #%s%s", episode, ext)
	remaining := maxFilenameBytes - len(suffix)
	if remaining <= 0 {
		return "", fmt.Errorf("episode and extension exceed filename limit")
	}
	return truncateUTF8WithEllipsis(workTitle, remaining) + suffix, nil
}

func truncateUTF8WithEllipsis(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…"
	if maxBytes < len(ellipsis) {
		return ""
	}
	limit := maxBytes - len(ellipsis)
	end := 0
	for end < len(s) {
		_, size := utf8.DecodeRuneInString(s[end:])
		if end+size > limit {
			break
		}
		end += size
	}
	return strings.TrimRightFunc(s[:end], unicode.IsSpace) + ellipsis
}

// BuildDestinationPath applies the optional output root to BuildPath without
// touching the filesystem. Batch callers use it to reserve destinations before
// a dry-run or move, so two sources cannot silently plan the same output.
func BuildDestinationPath(originalPath string, result *matcher.MatchResult, outputDir string, layout Layout) (string, error) {
	newPath, err := BuildPath(originalPath, result, layout)
	if err != nil {
		return "", err
	}
	if outputDir == "" {
		return newPath, nil
	}
	if layout == LayoutFlat {
		if filepath.Base(filepath.Clean(outputDir)) == RenamedDirectory {
			return filepath.Join(outputDir, filepath.Base(newPath)), nil
		}
		return filepath.Join(outputDir, RenamedDirectory, filepath.Base(newPath)), nil
	}
	workTitle := filepath.Base(filepath.Dir(newPath))
	return filepath.Join(outputDir, workTitle, filepath.Base(newPath)), nil
}

// Rename performs the actual rename if dryRun is false.
// If outputDir is non-empty, the destination is relocated there while
// preserving the structure computed by BuildPath for the given layout.
// Returns the result of the operation.
func Rename(originalPath string, result *matcher.MatchResult, dryRun bool, outputDir string, layout Layout) *RenameResult {
	return RenameWithReservations(originalPath, result, dryRun, outputDir, layout, nil)
}

// RenameWithReservations is the batch-aware form of Rename. When the
// canonical destination already exists or has been reserved by an earlier
// source in the same dry-run, the recording is placed under the work's
// duplicate directory with the first available one-based suffix.
func RenameWithReservations(originalPath string, result *matcher.MatchResult, dryRun bool, outputDir string, layout Layout, reserved map[string]string) *RenameResult {
	r := &RenameResult{
		OriginalPath: originalPath,
	}

	primaryPath, err := BuildDestinationPath(originalPath, result, outputDir, layout)
	if err != nil {
		r.Error = fmt.Errorf("build path: %w", err)
		return r
	}
	r.Confidence = result.Confidence

	// File collection and API matching can be separated by network requests.
	// Recheck the source immediately before previewing or moving it so a file
	// that disappeared or changed into a symlink/special file is not reported
	// as a valid dry-run and is never handed to the move path.
	info, err := os.Lstat(originalPath)
	if err != nil {
		r.Error = fmt.Errorf("check source %s: %w", originalPath, err)
		return r
	}
	if !info.Mode().IsRegular() {
		r.Error = fmt.Errorf("source is not a regular file: %s", originalPath)
		return r
	}

	r.WorkTitle = result.Work.Title
	r.EpisodeNum, _ = matcher.MatchResultEpisodeNumber(result)
	r.EpisodeLabel, _ = matcher.MatchResultEpisodeLabel(result)
	if result.Episode != nil {
		r.Subtitle = result.Episode.Title
	} else if result.RecordingEpisode != nil {
		r.Subtitle = result.RecordingEpisode.Subtitle
	}
	if result.FileSubtitle != "" {
		r.Subtitle = result.FileSubtitle
	}

	newPath, err := availableDestinationPath(originalPath, primaryPath, reserved)
	if err != nil {
		r.Error = err
		return r
	}
	r.NewPath = newPath

	// Check if already at the canonical or numbered duplicate destination.
	if filepath.Clean(originalPath) == filepath.Clean(newPath) {
		r.Renamed = true
		return r
	}

	if dryRun {
		r.Previewed = true
		return r
	}

	// Create directory
	dir := filepath.Dir(newPath)
	if err := fileops.MkdirAll(dir, 0o755); err != nil {
		r.Error = fmt.Errorf("create directory %s: %w", dir, err)
		return r
	}
	if info, err := os.Lstat(dir); err != nil {
		r.Error = fmt.Errorf("check destination directory %s: %w", dir, err)
		return r
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		r.Error = fmt.Errorf("destination directory is not a real directory: %s", dir)
		return r
	}

	// Perform rename
	if err := moveFile(originalPath, newPath); err != nil {
		r.Error = fmt.Errorf("rename failed: %w", err)
		return r
	}

	r.Renamed = true
	return r
}

func availableDestinationPath(originalPath, primaryPath string, reserved map[string]string) (string, error) {
	available, err := destinationAvailable(originalPath, primaryPath, reserved)
	if err != nil {
		return "", err
	}
	if available {
		return primaryPath, nil
	}

	duplicateDir := filepath.Join(filepath.Dir(primaryPath), "duplicate")
	if info, err := os.Lstat(duplicateDir); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("duplicate destination is not a real directory: %s", duplicateDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("check duplicate destination %s: %w", duplicateDir, err)
	}

	for sequence := 1; sequence < 1_000_000_000; sequence++ {
		name, err := numberedDuplicateFilename(filepath.Base(primaryPath), sequence)
		if err != nil {
			return "", err
		}
		candidate := filepath.Join(duplicateDir, name)
		available, err := destinationAvailable(originalPath, candidate, reserved)
		if err != nil {
			return "", err
		}
		if available {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no duplicate sequence available for %s", primaryPath)
}

func destinationAvailable(originalPath, candidate string, reserved map[string]string) (bool, error) {
	cleanCandidate := filepath.Clean(candidate)
	if filepath.Clean(originalPath) == cleanCandidate {
		return true, nil
	}
	if _, exists := reserved[cleanCandidate]; exists {
		return false, nil
	}
	if _, err := os.Lstat(candidate); err == nil {
		return false, nil
	} else if errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else {
		return false, fmt.Errorf("check destination %s: %w", candidate, err)
	}
}

func numberedDuplicateFilename(filename string, sequence int) (string, error) {
	if sequence <= 0 {
		return "", fmt.Errorf("duplicate sequence must be positive")
	}
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	suffix := fmt.Sprintf(" (%d)%s", sequence, ext)
	remaining := maxFilenameBytes - len(suffix)
	if remaining <= 0 {
		return "", fmt.Errorf("duplicate suffix and extension exceed filename limit")
	}
	stem = truncateUTF8WithEllipsis(stem, remaining)
	if stem == "" {
		return "", fmt.Errorf("duplicate filename is empty after truncation")
	}
	return stem + suffix, nil
}

// moveFile moves src to dst without ever replacing an existing destination.
// A hard link makes the common same-filesystem path atomic and O(1). If links
// are unavailable (most commonly across filesystems), it falls back to a
// copy-then-remove operation with the same no-replace guarantee.
func moveFile(src, dst string) error {
	before, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file: %s", src)
	}
	if err := os.Link(src, dst); err == nil {
		if err := fileops.Unchanged(src, before); err != nil {
			return errors.Join(err, os.Remove(dst))
		}
		if err := fileops.SyncDir(filepath.Dir(dst)); err != nil {
			return fmt.Errorf("sync destination %s; source retained: %w", dst, err)
		}
	} else if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("destination already exists: %s", dst)
	} else if err := copyFile(src, dst); err != nil {
		return err
	}
	if err := fileops.Unchanged(src, before); err != nil {
		return fmt.Errorf("%w (copy retained at %s)", err, dst)
	}
	if err := os.Remove(src); err != nil {
		return fmt.Errorf("remove original; destination retained at %s: %w", dst, err)
	}
	if err := fileops.SyncDir(filepath.Dir(src)); err != nil {
		return fmt.Errorf("source removed, destination retained at %s; sync source directory: %w", dst, err)
	}
	return nil
}

// copyFile copies src to dst via a unique temp file in dst's directory. It
// publishes the completed temp file without replacing an existing dst and
// never touches src.
func copyFile(src, dst string) error { return copyFileWith(src, dst, io.CopyN) }

func copyFileWith(src, dst string, copyContents func(io.Writer, io.Reader, int64) (int64, error)) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file: %s", src)
	}
	if err := fileops.Unchanged(src, info); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".anime-renamer-move-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		if cleanup := os.Remove(tmp.Name()); cleanup != nil && !errors.Is(cleanup, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove temp %s: %w", tmp.Name(), cleanup))
		}
	}()
	if err := fileops.PreserveOwner(tmp.Name(), info); err != nil {
		return err
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		return fmt.Errorf("set temp file mode: %w", err)
	}

	if _, err = copyContents(tmp, in, info.Size()); err != nil {
		return fmt.Errorf("copy contents: %w", err)
	}
	if err := fileops.Unchanged(src, info); err != nil {
		return err
	}
	if err := fileops.PreserveXattrs(src, tmp.Name()); err != nil {
		return err
	}
	if err := os.Chtimes(tmp.Name(), info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("sync copied file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close copied file: %w", err)
	}

	if err = publishTempFile(tmp.Name(), dst, info.Mode().Perm()); err != nil {
		return err
	}
	return nil
}

// publishTempFile installs a completed temp file at dst without overwriting.
// Hard-linking is atomic. Filesystems without hard-link support fall back to
// an O_EXCL copy, which retains the no-replace guarantee.
func publishTempFile(tmp, dst string, mode os.FileMode) error {
	return fileops.Publish(tmp, dst, mode)
}
