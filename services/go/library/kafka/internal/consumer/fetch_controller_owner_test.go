package consumer_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go-services/library/assert"
	"go-services/library/require"
)

// TestFetchController_IsSoleOwnerOfKgoPauseCalls enforces the invariant that
// no production file outside fetch_controller.go calls (or even names) kgo's
// pause/resume methods. If this test fails, pause/resume has leaked back out
// of the controller and the ordering guarantees no longer hold.
func TestFetchController_IsSoleOwnerOfKgoPauseCalls(t *testing.T) {
	const ownerFile = "fetch_controller.go"
	forbidden := []string{
		"PauseFetchTopics",
		"ResumeFetchTopics",
		"PauseFetchPartitions",
		"ResumeFetchPartitions",
		"SetOffsets",
	}

	// Scan this package and the public kafka package one level up.
	for _, dir := range []string{".", "../../"} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err, "read dir %s", dir)

		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			if dir == "." && name == ownerFile {
				continue
			}
			path := filepath.Join(dir, name)
			src, err := os.ReadFile(path)
			require.NoError(t, err, "read %s", path)
			for _, word := range forbidden {
				assert.False(t, bytes.Contains(src, []byte(word)),
					"%s references %s; all pause/resume calls must stay in %s", path, word, ownerFile)
			}
		}
	}
}
