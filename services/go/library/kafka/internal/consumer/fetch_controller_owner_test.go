package consumer_test

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go-services/library/assert"
	"go-services/library/require"
)

// TestFetchController_IsSoleOwnerOfKgoPauseCalls enforces the invariant that
// no production file outside fetch_controller.go calls (or even names) kgo's
// pause/resume/seek methods. If this test fails, fetch control has leaked back
// out of the controller and the ordering guarantees no longer hold.
func TestFetchController_IsSoleOwnerOfKgoPauseCalls(t *testing.T) {
	const ownerFile = "fetch_controller.go"
	forbidden := []string{
		"PauseFetchTopics",
		"ResumeFetchTopics",
		"PauseFetchPartitions",
		"ResumeFetchPartitions",
		"SetOffsets",
	}

	ownerPath, err := filepath.Abs(ownerFile)
	require.NoError(t, err, "resolve owner path")

	// Walk the whole kafka package tree, not just this directory: a nested
	// package must not be able to bypass the ownership rule.
	root := filepath.Join("..", "..")
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		absPath, absErr := filepath.Abs(path)
		if absErr != nil {
			return absErr
		}
		if absPath == ownerPath {
			return nil
		}
		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, word := range forbidden {
			assert.False(t, bytes.Contains(src, []byte(word)),
				"%s references %s; all pause/resume/seek calls must stay in %s", path, word, ownerFile)
		}
		return nil
	})
	require.NoError(t, err, "walk %s", root)
}
