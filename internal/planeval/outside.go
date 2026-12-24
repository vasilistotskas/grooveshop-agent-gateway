package planeval

import (
	"fmt"
	"os"
	"path/filepath"
)

// OutsideRepository refuses a folder inside a git work tree: what the
// command writes holds a reference's texts, or a real store's page, and the
// repository is public.
func OutsideRepository(dir string) error {
	at, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("planeval: %w", err)
	}
	for {
		if _, err := os.Lstat(filepath.Join(at, ".git")); err == nil {
			return fmt.Errorf("planeval: %s is inside the repository at %s; "+
				"write outside any repository", dir, at)
		}
		parent := filepath.Dir(at)
		if parent == at {
			return nil
		}
		at = parent
	}
}
