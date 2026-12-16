// Copyright 2026 Visor. Licensed under Apache-2.0. See LICENSE.

package login

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// PendingFile is the path of the file that keeps a claim between runs, so a
// later run can finish a sign-in that an earlier run started. The file holds
// the claim token, so it is readable only by its owner.
type PendingFile string

// Load returns the saved claim when there is one that can still be checked:
// complete and not yet expired.
func (f PendingFile) Load(now time.Time) (Claim, bool) {
	data, err := os.ReadFile(string(f))
	if err != nil {
		return Claim{}, false
	}
	var claim Claim
	if err := json.Unmarshal(data, &claim); err != nil {
		return Claim{}, false
	}
	if claim.ClaimToken == "" || claim.TokenEndpoint == "" || claim.Interval <= 0 || !now.Before(claim.ExpiresAt) {
		return Claim{}, false
	}
	return claim, true
}

// Save writes the claim to a new private file and moves it into place, so the
// claim token never lands in an existing file that others can read.
func (f PendingFile) Save(claim Claim) error {
	data, err := json.MarshalIndent(claim, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(string(f))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// os.CreateTemp creates the file readable and writable by its owner only.
	tmp, err := os.CreateTemp(dir, filepath.Base(string(f))+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // nothing to remove once the rename has happened
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), string(f))
}

// Delete removes the saved claim. Having none to remove is not an error.
func (f PendingFile) Delete() error {
	err := os.Remove(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
