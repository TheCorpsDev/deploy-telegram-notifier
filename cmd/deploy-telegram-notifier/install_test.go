package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeExecutable(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source-binary")
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertInstalled(t *testing.T, dir, content string) {
	t.Helper()
	destination := filepath.Join(dir, installedName)
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Fatalf("installed content = %q, want %q", got, content)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("installed mode = %v, want 0755", info.Mode().Perm())
	}
	assertNoTempFiles(t, dir)
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != installedName {
			t.Fatalf("unexpected file left in target: %s", entry.Name())
		}
	}
}

func TestInstallCopiesTheExecutable(t *testing.T) {
	source := writeExecutable(t, "binary v2")
	target := t.TempDir()
	var out bytes.Buffer

	if err := runInstall([]string{"--target", target}, source, &out, nil); err != nil {
		t.Fatal(err)
	}
	assertInstalled(t, target, "binary v2")
	if !strings.Contains(out.String(), "installed") || !strings.Contains(out.String(), sha256Hex([]byte("binary v2"))) {
		t.Fatalf("output = %q", out.String())
	}
}

func TestInstallReplacesAnOlderBinary(t *testing.T) {
	source := writeExecutable(t, "binary v2")
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, installedName), []byte("binary v1"), 0o555); err != nil {
		t.Fatal(err)
	}

	if err := runInstall([]string{"--target", target}, source, &bytes.Buffer{}, nil); err != nil {
		t.Fatal(err)
	}
	assertInstalled(t, target, "binary v2")
}

func TestInstallLeavesAnIdenticalBinaryAlone(t *testing.T) {
	source := writeExecutable(t, "binary v2")
	target := t.TempDir()
	destination := filepath.Join(target, installedName)
	if err := os.WriteFile(destination, []byte("binary v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(destination, past, past); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer

	if err := runInstall([]string{"--target", target}, source, &out, nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("identical binary was rewritten")
	}
	if !strings.Contains(out.String(), "already installed") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestInstallFixesPermissionsOfAnIdenticalBinary(t *testing.T) {
	source := writeExecutable(t, "binary v2")
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, installedName), []byte("binary v2"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := runInstall([]string{"--target", target}, source, &bytes.Buffer{}, nil); err != nil {
		t.Fatal(err)
	}
	assertInstalled(t, target, "binary v2")
}

func TestInstallFailureKeepsThePreviousBinary(t *testing.T) {
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, installedName), []byte("binary v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing")

	if err := runInstall([]string{"--target", target}, missing, &bytes.Buffer{}, nil); err == nil {
		t.Fatal("expected an error for an unreadable executable")
	}
	assertInstalled(t, target, "binary v1")
}

func TestInstallIntoMissingDirectoryFails(t *testing.T) {
	source := writeExecutable(t, "binary v2")
	target := filepath.Join(t.TempDir(), "missing")

	if err := runInstall([]string{"--target", target}, source, &bytes.Buffer{}, nil); err == nil {
		t.Fatal("expected an error for a missing target directory")
	}
}

func TestInstallRemovesStaleTemporaryFiles(t *testing.T) {
	source := writeExecutable(t, "binary v2")
	target := t.TempDir()
	stale := filepath.Join(target, tempFilePrefix+"123"+tempFileSuffix)
	if err := os.WriteFile(stale, []byte("half a binary"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := runInstall([]string{"--target", target}, source, &bytes.Buffer{}, nil); err != nil {
		t.Fatal(err)
	}
	assertInstalled(t, target, "binary v2")
}

func TestInstallHoldWaitsForTermination(t *testing.T) {
	source := writeExecutable(t, "binary v2")
	target := t.TempDir()
	terminated := make(chan os.Signal, 1)
	done := make(chan error, 1)

	go func() {
		done <- runInstall([]string{"--target", target, "--hold"}, source, &bytes.Buffer{}, terminated)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(target, installedName)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("binary was not installed before holding")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("install returned before the signal: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	terminated <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("install did not return after SIGTERM")
	}
	assertInstalled(t, target, "binary v2")
}

func TestNotifyTerminationCatchesSIGTERM(t *testing.T) {
	signals := notifyTermination()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case sig := <-signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("signal = %v, want SIGTERM", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SIGTERM was not delivered to the channel")
	}
}

func TestInstallCheck(t *testing.T) {
	source := writeExecutable(t, "binary v2")

	t.Run("missing", func(t *testing.T) {
		err := runInstall([]string{"--target", t.TempDir(), "--check"}, source, &bytes.Buffer{}, nil)
		if err == nil || !strings.Contains(err.Error(), "not installed") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("different", func(t *testing.T) {
		target := t.TempDir()
		if err := os.WriteFile(filepath.Join(target, installedName), []byte("binary v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := runInstall([]string{"--target", target, "--check"}, source, &bytes.Buffer{}, nil)
		if err == nil || !strings.Contains(err.Error(), sha256Hex([]byte("binary v2"))) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("not executable", func(t *testing.T) {
		target := t.TempDir()
		if err := os.WriteFile(filepath.Join(target, installedName), []byte("binary v2"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runInstall([]string{"--target", target, "--check"}, source, &bytes.Buffer{}, nil); err == nil {
			t.Fatal("expected an error for a non-executable binary")
		}
	})
	t.Run("identical", func(t *testing.T) {
		target := t.TempDir()
		if err := runInstall([]string{"--target", target}, source, &bytes.Buffer{}, nil); err != nil {
			t.Fatal(err)
		}
		if err := runInstall([]string{"--target", target, "--check"}, source, &bytes.Buffer{}, nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestInstallRejectsInvalidArguments(t *testing.T) {
	source := writeExecutable(t, "binary v2")
	target := t.TempDir()
	for name, args := range map[string][]string{
		"missing target":   {},
		"hold and check":   {"--target", target, "--hold", "--check"},
		"extra argument":   {"--target", target, "now"},
		"unknown flag":     {"--target", target, "--force"},
		"empty target arg": {"--target", ""},
	} {
		t.Run(name, func(t *testing.T) {
			if err := runInstall(args, source, &bytes.Buffer{}, nil); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	assertNoInstall(t, target)
}

func assertNoInstall(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("target should be empty, has %d entries", len(entries))
	}
}

// TestBuiltBinaryInstallsWithoutNotifierConfiguration builds the real command
// with a version set through -ldflags, as the release does, and runs it with an
// empty environment: the installer container has no Telegram configuration.
func TestBuiltBinaryInstallsWithoutNotifierConfiguration(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the command")
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not available")
	}
	binary := filepath.Join(t.TempDir(), installedName)
	build := exec.Command(goTool, "build", "-ldflags", "-X main.version=v9.9.9-test", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, output)
	}

	run := func(args ...string) (string, error) {
		command := exec.Command(binary, args...)
		command.Env = []string{}
		output, err := command.CombinedOutput()
		return string(output), err
	}

	output, err := run("version")
	if err != nil || strings.TrimSpace(output) != "v9.9.9-test" {
		t.Fatalf("version = %q, %v", output, err)
	}
	target := t.TempDir()
	if output, err := run("install", "--target", target); err != nil {
		t.Fatalf("install failed: %v\n%s", err, output)
	}
	if output, err := run("install", "--target", target, "--check"); err != nil {
		t.Fatalf("check failed: %v\n%s", err, output)
	}
	want, err := fileSHA256(binary)
	if err != nil {
		t.Fatal(err)
	}
	got, err := fileSHA256(filepath.Join(target, installedName))
	if err != nil || got != want {
		t.Fatalf("installed sha256 = %s, want %s (%v)", got, want, err)
	}
	if output, err := run("event"); err == nil || !strings.Contains(output, "TELEGRAM_BOT_TOKEN") {
		t.Fatalf("notifier commands must still require the configuration: %q, %v", output, err)
	}
}
