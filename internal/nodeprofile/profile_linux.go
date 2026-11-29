// Package nodeprofile installs immutable capture profiles in a bounded host directory.
package nodeprofile

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"golang.org/x/sys/unix"
)

// Profile holds the reviewed bytes and their content identity.
type Profile struct {
	Data []byte
	Hash string
}

func Load(path, hash string) (Profile, error) {
	p := Profile{Hash: hash}
	if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(hash) {
		return p, fmt.Errorf("invalid profile digest")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if len(data) == 0 || len(data) > 1<<20 || fmt.Sprintf("%x", sha256.Sum256(data)) != hash {
		return p, fmt.Errorf("profile contents do not match the expected digest")
	}
	p.Data = data
	return p, nil
}

func (p Profile) name() string {
	return "captured-" + p.Hash + ".json"
}

func directory(path string) (int, error) {
	return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func (p Profile) check(fd int) error {
	fileFD, err := unix.Openat(fd, p.name(), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fileFD), p.name())
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0444 {
		return fmt.Errorf("installed profile must be a regular read-only file")
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(len(p.Data))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(data, p.Data) {
		return fmt.Errorf("installed profile contents differ")
	}
	return nil
}

// Check verifies that the content-addressed profile is a read-only file with
// the expected bytes. The installer uses it for readiness.
func (p Profile) Check(path string) error {
	fd, err := directory(path)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return p.check(fd)
}

// Install publishes the complete profile at its digest-derived name. An
// existing file must pass the same mode and content checks as a new file.
func (p Profile) Install(path string) error {
	fd, err := directory(path)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err = p.check(fd); err == nil || !errors.Is(err, unix.ENOENT) {
		return err
	}
	var random [16]byte
	if _, err = rand.Read(random[:]); err != nil {
		return err
	}
	temp := ".captured-" + hex.EncodeToString(random[:])
	fileFD, err := unix.Openat(fd, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(fd, temp, 0)
	file := os.NewFile(uintptr(fileFD), temp)
	defer file.Close()
	if _, err = file.Write(p.Data); err != nil {
		return err
	}
	if err = file.Chmod(0444); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	// Publish the synced file in one rename. If another installer won the
	// race, the check below still verifies the final file's mode and bytes.
	if err = unix.Renameat2(fd, temp, fd, p.name(), unix.RENAME_NOREPLACE); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	if err = unix.Fsync(fd); err != nil {
		return err
	}
	return p.check(fd)
}
