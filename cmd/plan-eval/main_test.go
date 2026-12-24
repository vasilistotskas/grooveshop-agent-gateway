package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A result file that links into a repository refuses the run before any
// file is read or any provider called.
func TestARunWritesNothingThroughALinkIntoARepository(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o750))
	for _, name := range []string{resultsFile, reportFile} {
		t.Run(name, func(t *testing.T) {
			out := t.TempDir()
			target := filepath.Join(repo, name)
			require.NoError(t, os.WriteFile(target, nil, 0o600))
			require.NoError(t, os.Symlink(target, filepath.Join(out, name)))

			err := run(t.Context(), []string{"run", "-cases", "none",
				"-providers", "none", "-catalogues", "none", "-out", out},
				io.Discard)

			require.ErrorContains(t, err, "is inside the repository at "+repo)
		})
	}
}
