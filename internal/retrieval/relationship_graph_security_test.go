package retrieval

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildCodeRelationshipGraph_RejectsTraversalAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	outsideFile := filepath.Join(outside, "leak.go")
	if err := os.WriteFile(outsideFile, []byte("package leak\nfunc Secret() {}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	badPaths := []string{
		"../leak.go",
		`..\leak.go`,
		"/etc/passwd",
		"ok.go\x00.txt",
		"",
		".",
	}
	for _, p := range badPaths {
		chunks := []CodeChunk{{ID: 1, SourceFile: p, Kind: ChunkKindFunction, Name: "Fn"}}
		if _, err := BuildCodeRelationshipGraph(root, chunks); err == nil {
			t.Errorf("BuildCodeRelationshipGraph(%q) error = nil, want rejection", p)
		}
	}

	linkPath := filepath.Join(root, "escape.go")
	if err := os.Symlink(outsideFile, linkPath); err == nil {
		chunks := []CodeChunk{{ID: 1, SourceFile: "escape.go", Kind: ChunkKindFunction, Name: "Secret"}}
		if _, err := BuildCodeRelationshipGraph(root, chunks); err == nil {
			t.Error("BuildCodeRelationshipGraph() allowed symlink escape outside root")
		}
	}
}
