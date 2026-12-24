package server

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ticketFixtureDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "admit")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func issued(t *testing.T, device, dir string) string {
	t.Helper()
	token, err := Issue(device, dir)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestTicketMatchesDeviceAndPythonFormat(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "admit")
	for _, bad := range []string{"", "invalid:device", "x/y", "a\n", strings.Repeat("a", 65)} {
		if _, err := Issue(bad, dir); err == nil {
			t.Errorf("invalid device accepted: %q", bad)
		}
	}
	device := "Mac-1.0_lab"
	token := issued(t, device, dir)
	nonce, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(nonce) != 32 {
		t.Fatal("expected a 32-byte base64url ticket")
	}
	sum := sha256.Sum256([]byte(device + ":" + token))
	file := filepath.Join(dir, fmt.Sprintf("%x.ticket", sum))
	for path, mode := range map[string]os.FileMode{dir: 0700, file: 0600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("expected a private mode %o: %v", mode, err)
		}
	}
	if redeem("other", token, dir) || redeem(device, token+"x", dir) {
		t.Fatal("incorrect credentials accepted")
	}
	if !redeem(device, token, dir) || redeem(device, token, dir) {
		t.Fatal("only the first correct use must succeed")
	}
}

func TestConcurrentTicketRedemption(t *testing.T) {
	dir := ticketFixtureDir(t)
	token := issued(t, "device", dir)
	done := make(chan bool, 16)
	for i := 0; i < cap(done); i++ {
		go func() { done <- redeem("device", token, dir) }()
	}
	count := 0
	for i := 0; i < cap(done); i++ {
		if <-done {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("successful redemptions = %d, want 1", count)
	}
}

func TestTicketExpiryAndPruning(t *testing.T) {
	for _, age := range []time.Duration{5 * time.Minute, -time.Minute, 10 * time.Minute} {
		dir := ticketFixtureDir(t)
		token := issued(t, "dev", dir)
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 {
			t.Fatal("expected one ticket")
		}
		file := filepath.Join(dir, entries[0].Name())
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if age > 5*time.Minute {
			issued(t, "other", dir)
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Fatal("stale ticket survived pruning")
			}
		}
		if redeem("dev", token, dir) {
			t.Fatalf("accepted invalid ticket age %s", age)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal("invalid ticket survived redemption")
		}
	}
}

func TestPrivateTicketDirectory(t *testing.T) {
	dir := ticketFixtureDir(t)
	token := issued(t, "dev", dir)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Issue("dev", dir); err == nil {
		t.Fatal("issued in a shared directory")
	}
	if redeem("dev", token, dir) {
		t.Fatal("redeemed from a shared directory")
	}
	link := filepath.Join(t.TempDir(), "admit")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if _, err := Issue("dev", link); err == nil {
		t.Fatal("used a symlink as ticket directory")
	}
}

func TestExpiredClaimPruned(t *testing.T) {
	dir := ticketFixtureDir(t)
	file := ticketPath("dev", issued(t, "dev", dir), dir)
	used := file + ".used"
	if err := os.Rename(file, used); err != nil {
		t.Fatal(err)
	}
	issued(t, "other", dir)
	if _, err := os.Stat(used); err != nil {
		t.Fatal("fresh claim removed")
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(used, old, old); err != nil {
		t.Fatal(err)
	}
	issued(t, "another", dir)
	if _, err := os.Stat(used); !os.IsNotExist(err) {
		t.Fatal("expired claim left behind")
	}
}

func TestTicketPruningLeavesOtherFilesAlone(t *testing.T) {
	dir := ticketFixtureDir(t)
	other := filepath.Join(dir, "unrelated.ticket")
	if err := os.WriteFile(other, nil, 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(other, old, old); err != nil {
		t.Fatal(err)
	}
	issued(t, "valid", dir)
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
	if token, err := Issue("valid", other); err == nil || token != "" {
		t.Fatal("unusable ticket directory must not produce a token")
	}
}
