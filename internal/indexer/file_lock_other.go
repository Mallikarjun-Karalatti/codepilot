//go:build !unix

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

func lockFileExclusive(ctx context.Context, lockPath string) (*os.File, error) {
	const pollInterval = 5 * time.Millisecond
	for {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("acquire index lock %q: %w", lockPath, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func unlockFile(file *os.File) {
	if file == nil {
		return
	}
	name := file.Name()
	_ = file.Close()
	_ = os.Remove(name)
}

func syncDir(_ string) error {
	return nil
}
