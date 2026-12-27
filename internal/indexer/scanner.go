package indexer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ScannerOptions configures filesystem traversal policies.
type ScannerOptions struct {
	ExcludedDirectories []string
	IncludeTests        bool
}

// DefaultScannerOptions returns default exclusion rules for CodePilot.
func DefaultScannerOptions() ScannerOptions {
	return ScannerOptions{
		ExcludedDirectories: []string{".git", "vendor"},
		IncludeTests:        false,
	}
}

// RepositoryScanner walks a codebase and produces normalized FileSnapshot records.
type RepositoryScanner struct {
	Options ScannerOptions
}

// Scan walks rootDir and generates a deterministically sorted slice of FileSnapshot entries.
func (s *RepositoryScanner) Scan(ctx context.Context, rootDir string) ([]FileSnapshot, error) {
	if s == nil {
		return nil, fmt.Errorf("repository scanner must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cleanRoot := filepath.Clean(rootDir)
	info, err := os.Stat(cleanRoot)
	if err != nil {
		return nil, fmt.Errorf("stat repository root %q: %w", rootDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("repository root %q is not a directory", rootDir)
	}
	rootFS, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return nil, fmt.Errorf("open repository root %q: %w", rootDir, err)
	}
	defer rootFS.Close()

	excludedNames := make(map[string]struct{}, len(s.Options.ExcludedDirectories)+1)
	excludedPaths := make(map[string]struct{})
	for _, dir := range s.Options.ExcludedDirectories {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			continue
		}
		clean := filepath.ToSlash(filepath.Clean(trimmed))
		clean = strings.Trim(clean, "/")
		if clean == "" || clean == "." {
			continue
		}
		if strings.Contains(clean, "/") {
			excludedPaths[clean] = struct{}{}
		} else {
			excludedNames[clean] = struct{}{}
		}
	}
	// .git is unconditionally excluded regardless of user options
	excludedNames[".git"] = struct{}{}

	var snapshots []FileSnapshot

	err = filepath.WalkDir(cleanRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if d.IsDir() {
			if path == cleanRoot {
				return nil
			}
			if _, excluded := excludedNames[d.Name()]; excluded {
				return filepath.SkipDir
			}
			if len(excludedPaths) > 0 {
				relDir, err := filepath.Rel(cleanRoot, path)
				if err != nil {
					return fmt.Errorf("rel path for %q: %w", path, err)
				}
				if _, excluded := excludedPaths[filepath.ToSlash(relDir)]; excluded {
					return filepath.SkipDir
				}
			}
			return nil
		}

		// Only Go source files
		if filepath.Ext(path) != ".go" {
			return nil
		}

		// Skip tests if not explicitly included
		if !s.Options.IncludeTests && strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}

		relPath, err := filepath.Rel(cleanRoot, path)
		if err != nil {
			return fmt.Errorf("rel path for %q: %w", path, err)
		}
		normalizedPath := filepath.ToSlash(relPath)

		// Stat through os.OpenRoot so escaping symlinks are rejected and
		// non-regular files (FIFOs, devices, sockets, directories) are skipped
		// without calling open(2).
		fileInfo, err := rootFS.Stat(filepath.FromSlash(normalizedPath))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// File (or symlink target) deleted during traversal; skip gracefully.
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 && isPathEscapeError(err) {
				// Symlink resolves outside the repository root; exclude it.
				return nil
			}
			return fmt.Errorf("file info for %q: %w", path, err)
		}
		if !fileInfo.Mode().IsRegular() {
			return nil
		}

		snapshots = append(snapshots, FileSnapshot{
			Path:    normalizedPath,
			Size:    fileInfo.Size(),
			ModTime: fileInfo.ModTime(),
		})

		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("walk repository %q: %w", rootDir, err)
	}

	sort.Slice(snapshots, func(i, j int) bool {
		return snapshots[i].Path < snapshots[j].Path
	})

	return snapshots, nil
}

func isPathEscapeError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "escapes from parent")
}
