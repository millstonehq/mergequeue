// Package dir implements a local object store.
package dir

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type Store struct{ root *os.Root }

func Open(directory string) (*Store, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

func (s *Store) Close() error { return s.root.Close() }

func keyPath(key string) (string, error) {
	if key == "." || key != path.Clean(key) || !fs.ValidPath(key) {
		return "", fs.ErrInvalid
	}
	return filepath.Localize(key)
}

func (s *Store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	filename, err := keyPath(key)
	if err != nil {
		return nil, false, err
	}
	data, err := s.root.ReadFile(filename)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func (s *Store) Put(ctx context.Context, key string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	filename, err := keyPath(key)
	if err != nil {
		return err
	}
	if err := s.root.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		return err
	}
	// Reserve a hidden temporary object with an exclusive create before replacing the key.
	fileID := make([]byte, 16)
	rand.Read(fileID)
	temp := filepath.Join(filepath.Dir(filename), ".mq-put-"+hex.EncodeToString(fileID))
	f, err := s.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer s.root.Remove(temp)
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close(), ctx.Err()); err != nil {
		return err
	}
	return s.root.Rename(temp, filename)
}

func (s *Store) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	err := fs.WalkDir(s.root.FS(), ".", func(key string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() && entry.Type().IsRegular() && !strings.HasPrefix(path.Base(key), ".mq-put-") && strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
		return nil
	})
	return keys, err
}
