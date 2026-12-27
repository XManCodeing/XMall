//go:build darwin || linux

package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XManCodeing/XMall/internal/version"
)

const validReport = `{"protocol":1,"target_version":"v1.8.0","source_schema":51,"target_schema":51,"ready":true,"blockers":[]}`

// 只允许读取测试提供的两个内存响应；不会连接网络或触碰当前可执行文件。
type archiveTransport map[string][]byte

func (f archiveTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body, ok := f[r.URL.String()]
	if !ok {
		return nil, errors.New("unexpected download")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
}

func isolatedLaunch(t *testing.T) string {
	t.Helper()
	oldDir, oldInfo, oldArgs, oldEnv := launchCWD, launchCWDInfo, launchArgs, launchEnv
	t.Cleanup(func() { launchCWD, launchCWDInfo, launchArgs, launchEnv = oldDir, oldInfo, oldArgs, oldEnv })
	launchCWD = t.TempDir()
	info, err := os.Stat(launchCWD)
	if err != nil {
		t.Fatal(err)
	}
	launchCWDInfo = info
	launchArgs = []string{"xmall", "-mode", "api"}
	launchEnv = []string{"PREVIEW_TEST_SOURCE=launch"}
	return launchCWD
}

func fakeUpdate(t *testing.T, entries []rawTarEntry, prefix string) (*Manager, *version.Release, string) {
	t.Helper()
	path := seedUpgraded(t, BackupInfo{PreviousVersion: "v1.6.0", TargetVersion: "v1.7.0", MigrationStarted: true, NewVersionStarted: true})
	if err := writeRollbackMarker(path, "v1.6.1"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "archive.tar.gz")
	writeTarGzRaw(t, file, entries)
	archive, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	name := prefix + "v1.8.0" + PlatformAssetSuffix()
	checksums := []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(archive), name))
	base := "https://github.com/example/releases/releases/download/v1.8.0/"
	r := &version.Release{TagName: "v1.8.0", Preview: version.PreviewContract{Protocol: 1, SourceSchema: 51, TargetSchema: 51}, Assets: []version.Asset{
		{Name: name, DownloadURL: base + name}, {Name: "checksums.txt", DownloadURL: base + "checksums.txt"},
	}}
	if prefix == nextArchivePrefix {
		r.ChecksumsSHA256 = fmt.Sprintf("%x", sha256.Sum256(checksums))
		r.Preview.TargetSchema = 53
	}
	m := NewManager("example/releases")
	m.detect = func() Capability { return Capability{CanUpdate: true, ExecPath: path} }
	m.fetchLatest = func(context.Context) (*version.Release, error) { return r, nil }
	m.updater.client.Transport = archiveTransport{base + name: archive, base + "checksums.txt": checksums}
	return m, r, path
}

func fakeScript(body string) string {
	return `#!/bin/sh
set -eu
[ "$#" = 3 ] && [ "$1" = migrate ] && [ "$2" = preview ] && [ "$3" = --format=json ] || exit 3
[ "$PREVIEW_TEST_SOURCE" = launch ] || exit 4
printf 'ran' > invoked
printf 'not-a-real-credential' >&2
` + body + "\n"
}

func assertUnchanged(t *testing.T, path string) func() {
	t.Helper()
	before := map[string]string{}
	for _, p := range []string{path, backupPath(path), metadataPath(path), rollbackMarkerPath(path)} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		before[p] = string(data)
	}
	return func() {
		t.Helper()
		for p, want := range before {
			data, err := os.ReadFile(p)
			if err != nil || string(data) != want {
				t.Fatalf("changed %s: %v", filepath.Base(p), err)
			}
		}
		if artifacts, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".xmall-update-*")); err != nil || len(artifacts) != 0 {
			t.Fatal("temporary archive leaked")
		}
		if RestartRequested() || restartReserved.Load() {
			t.Fatal("unexpected restart")
		}
	}
}

func TestApplyNeverSwapsRejectedPreview(t *testing.T) {
	ready := "printf '%s' '" + validReport + "'"
	for _, tc := range []struct {
		name, marker, body string
		want               error
		executed           bool
	}{
		{"no marker", "", ready, errPreviewUnsupported, false},
		{"wrong marker", strings.Replace(testMarker, ":1,", ":2,", 1), ready, errPreviewUnsupported, false},
		{"wrong schema marker", strings.Replace(testMarker, ":51}", ":53}", 1), ready, errPreviewUnsupported, false},
		{"duplicate marker", testMarker, ready, errPreviewUnsupported, false},
		{"bad digest", testMarker, ready, ErrChecksumMismatch, false},
		{"bad checksum", testMarker, ready, ErrChecksumMismatch, false},
		{"wrong platform tag", testMarker, ready, ErrAssetNotFound, false},
		{"manual confirmation", testMarker, ready, errPreviewConfirmation, false},
		{"changed cwd", testMarker, ready, errPreviewContext, false},
		{"empty", testMarker, "exit 0", version.ErrPreviewInvalid, true},
		{"garbage", testMarker, "printf 'not-a-real-credential'", version.ErrPreviewInvalid, true},
		{"oversize", testMarker, ready + "; printf '%300000s' ''", version.ErrPreviewInvalid, true},
		{"wrong source", testMarker, strings.Replace(ready, ":51,", ":50,", 1), version.ErrPreviewMismatch, true},
		{"wrong target", testMarker, strings.Replace(ready, "v1.8.0", "v1.8.1", 1), version.ErrPreviewMismatch, true},
		{"blockers", testMarker, strings.Replace(ready, "[]", `["not-a-real-credential"]`, 1), version.ErrPreviewBlocked, true},
		{"not ready", testMarker, strings.Replace(ready, "true", "false", 1), version.ErrPreviewBlocked, true},
		{"known blocker", testMarker, strings.Replace(strings.Replace(ready, "true", "false", 1), "[]", `["invalid_ledger","not-a-real-credential"]`, 1) + "; exit 2", version.ErrPreviewBlocked, true},
		{"exit 1", testMarker, ready + "; exit 1", errPreviewExecution, true},
		{"exit 2", testMarker, ready + "; exit 2", version.ErrPreviewBlocked, true},
		{"timeout", testMarker, "exec /bin/sleep 5", errPreviewTimeout, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := isolatedLaunch(t)
			entries := []rawTarEntry{{name: binaryName, content: fakeScript(tc.body)}}
			if tc.marker != "" {
				entries = append(entries, rawTarEntry{name: previewMarkerName, content: tc.marker})
			}
			if tc.name == "duplicate marker" {
				entries = append(entries, rawTarEntry{name: "internal/version/" + previewMarkerName, content: testMarker})
			}
			m, r, path := fakeUpdate(t, entries, archivePrefix)
			check := assertUnchanged(t, path)
			ctx := context.Background()
			switch tc.name {
			case "bad digest":
				r.ChecksumsSHA256 = strings.Repeat("0", 64)
			case "bad checksum":
				m.updater.client.Transport.(archiveTransport)[r.Assets[0].DownloadURL] = []byte("corrupted")
			case "wrong platform tag":
				r.Assets[0].Name = strings.Replace(r.Assets[0].Name, "v1.8.0", "v1.8.1", 1)
				r.Assets[0].DownloadURL = "https://github.com/example/releases/releases/download/v1.8.0/" + r.Assets[0].Name
			case "manual confirmation":
				launchArgs = append(launchArgs, "--confirm-file=not-a-real-credential")
			case "changed cwd":
				launchCWD = t.TempDir()
			case "timeout":
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 500*time.Millisecond)
				defer cancel()
			}
			unlock, err := acquireBinaryLock(path)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			err = m.updater.applyLocked(ctx, r, path, func(stage Stage, percent int) {
				if stage == StageSwapping {
					t.Fatal("entered swap stage on rejected preview")
				}
				if stage == StageVerifying && percent == 100 {
					if err := rollbackAt(path, true); !errors.Is(err, ErrUpdateInProgress) {
						t.Fatalf("lock not held: %v", err)
					}
				}
			})
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "not-a-real-credential") {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.name == "known blocker" && publicUpdateError(StageVerifying, err) != version.ErrPreviewBlocked.Error()+": invalid_ledger" {
				t.Fatal("known blocker was not safely reported")
			}
			if _, err := os.Stat(filepath.Join(cwd, "invoked")); (err == nil) != tc.executed {
				t.Fatalf("executed: %v, want %v", err == nil, tc.executed)
			}
			check()
		})
	}
}

func TestManagerOnlySwapsAfterValidatedPreview(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		fail         bool
	}{
		{"repair", archivePrefix, false}, {"pinned", nextArchivePrefix, false}, {"redacted block", nextArchivePrefix, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := isolatedLaunch(t)
			marker, report := testMarker, validReport
			if tc.prefix == nextArchivePrefix {
				marker = strings.Replace(marker, ":51}", ":53}", 1)
				report = strings.Replace(report, `"target_schema":51`, `"target_schema":53`, 1)
			}
			if tc.fail {
				report = strings.Replace(report, "[]", `["not-a-real-credential"]`, 1)
			}
			script := fakeScript("printf '%s' '" + report + "'")
			m, r, path := fakeUpdate(t, []rawTarEntry{{name: "internal/version/" + previewMarkerName, content: marker}, {name: binaryName, content: script}}, tc.prefix)
			check := assertUnchanged(t, path)
			if tc.prefix == nextArchivePrefix {
				if _, _, _, err := selectAssets(r.Assets, archivePrefix); !errors.Is(err, ErrAssetNotFound) {
					t.Fatal("legacy updater could select next archive")
				}
			}
			if err := m.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for m.Running() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			state := m.Snapshot()
			if _, err := os.Stat(filepath.Join(cwd, "invoked")); err != nil {
				t.Fatal("launch context or arguments not preserved")
			}
			unlock, err := acquireBinaryLock(path)
			if err != nil {
				t.Fatal("manager leaked lock")
			}
			defer unlock()
			if tc.fail {
				if state.Status != StatusFailed || state.Error != version.ErrPreviewBlocked.Error() || state.RestartRequired {
					t.Fatalf("unsafe failure: %+v", state)
				}
				check()
				return
			}
			if state.Status != StatusSucceeded || !state.RestartRequired || RestartRequested() {
				t.Fatalf("bad state: %+v", state)
			}
			if err := m.Start(context.Background()); !errors.Is(err, ErrUpdateInProgress) || !m.Snapshot().RestartRequired || m.Running() {
				t.Fatalf("second update changed pending restart state: %v", err)
			}
			current, _ := os.ReadFile(path)
			previous, _ := os.ReadFile(backupPath(path))
			info, known, err := ReadBackupInfo(path)
			if string(current) != script || string(previous) != "new-binary" || !known || err != nil || info.TargetVersion != r.TagName || info.MigrationStarted || info.NewVersionStarted {
				t.Fatalf("unexpected swap metadata: %+v", info)
			}
		})
	}
}
