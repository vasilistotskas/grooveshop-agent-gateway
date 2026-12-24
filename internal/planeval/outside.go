package planeval

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// OutsideRepository refuses a path that a write would put inside a git work
// tree, its symbolic links followed: what the command writes holds a
// reference's texts, or a real store's page, and the repository is public.
func OutsideRepository(path string) error {
	at, err := landing(path)
	if err != nil {
		return fmt.Errorf("planeval: %w", err)
	}
	for {
		if _, err := os.Lstat(filepath.Join(at, ".git")); err == nil {
			return fmt.Errorf("planeval: %s is inside the repository at %s; "+
				"write outside any repository", path, at)
		}
		parent := filepath.Dir(at)
		if parent == at {
			return nil
		}
		at = parent
	}
}

// landing is where a write to path lands: the links of what exists of it
// followed, what does not exist yet as written.
func landing(path string) (string, error) {
	at, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	missing := ""
	for {
		followed, err := filepath.EvalSymlinks(at)
		if err == nil {
			return filepath.Join(followed, missing), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// A write through a link to nothing creates what it names.
		if _, err := os.Lstat(at); err == nil {
			return "", fmt.Errorf("%s is a symbolic link to nothing", at)
		}
		missing = filepath.Join(filepath.Base(at), missing)
		at = filepath.Dir(at)
	}
}
