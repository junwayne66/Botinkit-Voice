package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const ticketTTL = 5 * time.Minute

var (
	deviceID   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	ticketFile = regexp.MustCompile(`^[0-9a-f]{64}\.ticket(\.used)?$`)
)

func ticketPath(device, token, dir string) string {
	digest := sha256.Sum256([]byte(device + ":" + token))
	return filepath.Join(dir, hex.EncodeToString(digest[:])+".ticket")
}

func privateDirectory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode().Perm() == 0700
}

// EnsurePrivateDir never changes permissions of a pre-existing directory.
func EnsurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil || !privateDirectory(path) {
		return errors.New("private runtime directory required")
	}
	return nil
}

// Issue creates a device-bound ticket. Only the digest goes on disk.
func Issue(device, dir string) (string, error) {
	if !deviceID.MatchString(device) {
		return "", errors.New("invalid device")
	}
	if err := EnsurePrivateDir(dir); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if !ticketFile.MatchString(e.Name()) {
			continue
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) >= ticketTTL {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(secret[:])
	f, err := os.OpenFile(ticketPath(device, token, dir), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return token, nil
}

func redeem(device, token, dir string) bool {
	if !deviceID.MatchString(device) || token == "" || !privateDirectory(dir) {
		return false
	}
	path := ticketPath(device, token, dir)
	// Claim by rename: concurrent unlinks can both report success on macOS.
	claimed := path + ".used"
	if err := os.Rename(path, claimed); err != nil {
		return false
	}
	defer os.Remove(claimed)
	info, err := os.Lstat(claimed)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	age := time.Since(info.ModTime())
	return age >= 0 && age < ticketTTL
}
