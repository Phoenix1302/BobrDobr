//go:build !windows

package updater

import "os"

func openInstaller(path string) (*os.File, error) { return os.Open(path) }
