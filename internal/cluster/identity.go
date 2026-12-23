// Package cluster holds what the nodes of a replicated blob store need to
// recognise and talk to each other.
package cluster

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	replicaIDFile = "replica-id"
	replicaIDLen  = 16 // bytes, written as 32 hex digits
)

// LoadReplicaID returns the identity of the replica whose data is in dataDir,
// creating it on the first start. It lives with the data, so a replaced disk
// is a new replica.
func LoadReplicaID(dataDir string) (string, error) {
	path := filepath.Join(dataDir, replicaIDFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createReplicaID(path)
	}
	if err != nil {
		return "", err
	}
	// A damaged file is left for the operator: a new ID would silently turn
	// this disk into another replica.
	if raw, err := hex.DecodeString(string(data)); err != nil || len(raw) != replicaIDLen {
		return "", fmt.Errorf("%s: replica-id is corrupt: want %d hex digits", path, 2*replicaIDLen)
	}
	return string(data), nil
}

// createReplicaID writes a new ID to a temp file and renames it into place, so
// a crash leaves a whole file or none.
func createReplicaID(path string) (string, error) {
	raw := make([]byte, replicaIDLen)
	rand.Read(raw) // never fails
	id := hex.EncodeToString(raw)

	f, err := os.CreateTemp(filepath.Dir(path), replicaIDFile+"-*") // mode 0600
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name()) // a no-op after the rename
	_, err = f.WriteString(id)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return "", err
	}
	return id, nil
}
