package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// version is set at build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

const (
	installedName  = "deploy-telegram-notifier"
	tempFilePrefix = "." + installedName + "-"
	tempFileSuffix = ".tmp"
)

// runInstall copies the running executable (source) into the target
// directory. It is what the installer container runs: the binary stays on the
// host, where docker-digest-updater executes it, and the container only
// delivers new versions. With --hold it then waits for a termination signal so
// that the container keeps running; with --check it only verifies that the
// installed binary is identical to source, which is the container healthcheck.
func runInstall(args []string, source string, out io.Writer, terminated <-chan os.Signal) error {
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	target := flags.String("target", "", "directory that receives the "+installedName+" binary")
	hold := flags.Bool("hold", false, "after installing, wait for SIGTERM or SIGINT and exit cleanly")
	check := flags.Bool("check", false, "only verify that the installed binary matches this executable")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("install: unexpected argument %q", flags.Arg(0))
	}
	if *target == "" {
		return fmt.Errorf("install: --target is required")
	}
	if *hold && *check {
		return fmt.Errorf("install: --hold and --check cannot be combined")
	}
	destination := filepath.Join(*target, installedName)

	if *check {
		return checkInstalled(source, destination)
	}

	sum, changed, err := installBinary(source, *target)
	if err != nil {
		return err
	}
	if changed {
		fmt.Fprintf(out, "installed %s (sha256 %s) at %s\n", version, sum, destination)
	} else {
		fmt.Fprintf(out, "%s (sha256 %s) is already installed at %s\n", version, sum, destination)
	}
	if *hold {
		sig := <-terminated
		fmt.Fprintf(out, "received %s, exiting\n", sig)
	}
	return nil
}

// notifyTermination must be called before the installation starts: as PID 1
// in a container the process gets no default handling for SIGTERM, so a
// signal that arrives before signal.Notify would otherwise be ignored and
// Docker would have to kill the container.
func notifyTermination() <-chan os.Signal {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	return signals
}

// installBinary writes source into dir atomically: a temporary file in the
// same directory, mode 0755, fsync, then rename over the final name. A failure
// at any step leaves the previously installed binary untouched.
func installBinary(source, dir string) (sum string, changed bool, err error) {
	content, err := os.ReadFile(source)
	if err != nil {
		return "", false, fmt.Errorf("install: read executable: %w", err)
	}
	sum = sha256Hex(content)
	destination := filepath.Join(dir, installedName)

	removeStaleTempFiles(dir)

	if current, err := os.ReadFile(destination); err == nil && bytes.Equal(current, content) {
		if info, err := os.Stat(destination); err == nil && info.Mode().Perm() == 0o755 {
			return sum, false, nil
		}
	}

	temp, err := os.CreateTemp(dir, tempFilePrefix+"*"+tempFileSuffix)
	if err != nil {
		return "", false, fmt.Errorf("install: create temporary file: %w", err)
	}
	tempName := temp.Name()
	defer func() {
		if err != nil {
			_ = temp.Close()
			_ = os.Remove(tempName)
		}
	}()
	if _, err = temp.Write(content); err != nil {
		return "", false, fmt.Errorf("install: write temporary file: %w", err)
	}
	if err = temp.Chmod(0o755); err != nil {
		return "", false, fmt.Errorf("install: chmod temporary file: %w", err)
	}
	if err = temp.Sync(); err != nil {
		return "", false, fmt.Errorf("install: sync temporary file: %w", err)
	}
	if err = temp.Close(); err != nil {
		return "", false, fmt.Errorf("install: close temporary file: %w", err)
	}
	if err = os.Rename(tempName, destination); err != nil {
		return "", false, fmt.Errorf("install: rename into place: %w", err)
	}
	// Persist the rename itself; not every filesystem supports syncing a
	// directory, and the binary is already in place, so this is best effort.
	if handle, dirErr := os.Open(dir); dirErr == nil {
		_ = handle.Sync()
		_ = handle.Close()
	}
	return sum, true, nil
}

// checkInstalled succeeds only when the installed binary has the same SHA-256
// as source. Comparing content is stricter than comparing versions: two builds
// of the same tag are still told apart.
func checkInstalled(source, destination string) error {
	want, err := fileSHA256(source)
	if err != nil {
		return fmt.Errorf("check: read executable: %w", err)
	}
	got, err := fileSHA256(destination)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check: %s is not installed", destination)
	}
	if err != nil {
		return fmt.Errorf("check: read installed binary: %w", err)
	}
	if got != want {
		return fmt.Errorf("check: %s has sha256 %s, want %s", destination, got, want)
	}
	info, err := os.Stat(destination)
	if err != nil {
		return fmt.Errorf("check: %w", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("check: %s is not executable", destination)
	}
	return nil
}

// removeStaleTempFiles deletes temporary files left behind by an installation
// that was interrupted, for example by a container killed mid-copy.
func removeStaleTempFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && strings.HasPrefix(name, tempFilePrefix) && strings.HasSuffix(name, tempFileSuffix) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
