package version

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

const (
	testAnchor    = `{"tag_name":"v1.7.0","assets":[{"name":"xmall-update-v51.json","browser_download_url":"https://github.com/example/releases/releases/download/v1.7.0/xmall-update-v51.json"}]}`
	testPointer   = `{"anchor_version":"v1.7.0","target_version":"v1.8.0","protocol":1,"source_schema":51,"target_schema":53,"checksums_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	testCandidate = `{"tag_name":"v1.8.0","assets":[{"name":"checksums.txt","browser_download_url":"https://github.com/example/releases/releases/download/v1.8.0/checksums.txt"}]}`
)

func mockUpdateChannel(t *testing.T, anchor, pointer, candidate string) *int {
	t.Helper()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	calls := 0
	http.DefaultTransport = sourceTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		var body string
		switch r.URL.String() {
		case "https://api.github.com/repos/example/releases/releases/latest":
			body = anchor
		case "https://github.com/example/releases/releases/download/v1.7.0/xmall-update-v51.json":
			if pointer == "redirect" {
				return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"https://evil.invalid/other"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			}
			body = pointer
		case "https://api.github.com/repos/example/releases/releases/tags/v1.8.0":
			body = candidate
		default:
			t.Fatalf("unexpected request: %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	return &calls
}

func TestCheckAndFetchUseSamePinnedCandidate(t *testing.T) {
	old := Version
	Version = "v1.7.0"
	t.Cleanup(func() { Version = old })
	calls := mockUpdateChannel(t, testAnchor, testPointer, testCandidate)
	result, err := CheckLatestRelease(context.Background(), "example/releases")
	if err != nil || !result.HasUpdate || result.LatestVersion != "v1.8.0" {
		t.Fatalf("check: %+v, %v", result, err)
	}
	r, err := FetchLatestRelease(context.Background(), "example/releases")
	if err != nil || r.TagName != result.LatestVersion || r.Preview != (PreviewContract{1, 51, 53}) || r.ChecksumsSHA256 != strings.Repeat("a", 64) || *calls != 6 {
		t.Fatalf("fetch: %+v, %v, calls=%v", r, err, *calls)
	}
}

func TestLatestOnlyAllowsPackagedTransitionContract(t *testing.T) {
	calls := mockUpdateChannel(t, `{"tag_name":"v1.6.0"}`, "", "")
	r, err := FetchLatestRelease(context.Background(), "example/releases")
	marker, readErr := os.ReadFile("xmall-preview.json")
	if err != nil || readErr != nil || *calls != 1 || !r.AcceptsPreviewMarker(marker) {
		t.Fatalf("transition: %v, %v", err, readErr)
	}
	if r.AcceptsPreviewMarker([]byte(`{"protocol":1,"source_schema":51,"target_schema":53}`)) {
		t.Fatal("latest bypassed schema gate")
	}
}

func TestInvalidPointerFailsWithoutLatestFallback(t *testing.T) {
	for name, pointer := range map[string]string{
		"missing": `{}`, "trailing": testPointer + `{}`, "large": testPointer + strings.Repeat(" ", 4096), "redirect": "redirect",
		"bad anchor":     strings.Replace(testPointer, "v1.7.0", "v1.7.2", 1),
		"non-increasing": strings.Replace(testPointer, "v1.8.0", "v1.6.9", 1),
		"prerelease":     strings.Replace(testPointer, "v1.8.0", "v1.8.0-rc.1", 1),
		"path":           strings.Replace(testPointer, "v1.8.0", "../other", 1),
		"source":         strings.Replace(testPointer, ":51", ":50", 1),
		"target":         strings.Replace(testPointer, ":53", ":52", 1),
		"unsupported":    strings.Replace(testPointer, ":1,", ":2,", 1),
		"digest":         strings.Replace(testPointer, "aaaa", "zzz", 1),
		"extra field":    strings.Replace(testPointer, "{", `{"url":"injected",`, 1),
		"duplicate":      strings.Replace(testPointer, "{", `{"target_version":"v1.7.1",`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			calls := mockUpdateChannel(t, testAnchor, pointer, testCandidate)
			if r, err := FetchLatestRelease(context.Background(), "example/releases"); err == nil || r != nil || *calls != 2 {
				t.Fatalf("got %+v, %v after %d calls", r, err, *calls)
			}
		})
	}
}

func TestReleaseChannelRejectsMixedOrMislabeledArchives(t *testing.T) {
	const tag = "v1.8.0"
	r := &Release{TagName: tag, Assets: []Asset{{Name: "xmall-next_v1.8.0_Linux_arm64.tar.gz"}, {Name: "xmall_1.8.0_checksums.txt"}}}
	if archiveChannel(r, TransitionArchivePrefix) || !archiveChannel(r, NextArchivePrefix) {
		t.Fatal("incorrect channel separation")
	}
	r.Assets = append(r.Assets, Asset{Name: "xmall_v1.8.0_Darwin_arm64.tar.gz"})
	if archiveChannel(r, NextArchivePrefix) || archiveChannel(r, TransitionArchivePrefix) {
		t.Fatal("mixed channels allowed")
	}
	r.Assets = []Asset{{Name: "xmall-next_v1.8.1_Linux_arm64.tar.gz"}}
	if archiveChannel(r, NextArchivePrefix) {
		t.Fatal("wrong tag allowed")
	}
}

func TestReleaseRejectsWrongTagOrSource(t *testing.T) {
	for i, tc := range []struct {
		anchor, candidate string
		wantCalls         int
	}{
		{`{"tag_name":"v1.5.9"}`, testCandidate, 1},
		{`{"tag_name":"v1.7.0-rc.1"}`, testCandidate, 1},
		{strings.Replace(testAnchor, "example/releases", "another/repo", 1), testCandidate, 1},
		{testAnchor, `{"tag_name":"v1.8.1"}`, 3},
		{testAnchor, `{"tag_name":"v1.8.0","draft":true}`, 3},
		{testAnchor, `{"tag_name":"v1.8.0","prerelease":true}`, 3},
		{testAnchor, strings.Replace(testCandidate, "example/releases", "another/repo", 1), 3},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			calls := mockUpdateChannel(t, tc.anchor, testPointer, tc.candidate)
			if r, err := FetchLatestRelease(context.Background(), "example/releases"); err == nil || r != nil || *calls != tc.wantCalls {
				t.Fatalf("got %+v, %v after %d calls", r, err, *calls)
			}
		})
	}
}

func TestPreviewRequiresExactReport(t *testing.T) {
	r := Release{TagName: "v1.8.0", Preview: PreviewContract{1, 51, 53}}
	const valid = `{"protocol":1,"target_version":"v1.8.0","source_schema":51,"target_schema":53,"ready":true,"blockers":[]}`
	if err := r.CheckPreviewReport([]byte(valid + "\n")); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"{", `{"protocol":1,`}, {"{", `{"Ready":true,`}, {"{", `{"other":1,`}, {"}", `} {}`}, {"}", "} diagnostics"},
		{`"blockers":[]`, `"blockers":null`}, {`,"blockers":[]`, ``}, {"[]", `[null]`}, {"[]", `["not-a-real-credential"]`},
		{`"ready":true`, `"ready":"true"`}, {"true", "false"}, {"true", "null"}, {`"ready":true,`, ``},
		{`"protocol":1`, `"protocol":2`}, {"51", "50"}, {"53", "52"}, {"53", "53.0"}, {"53", "9223372036854775808"}, {"v1.8.0", "v1.8.1"},
	} {
		invalid := strings.Replace(valid, pair[0], pair[1], 1)
		if err := r.CheckPreviewReport([]byte(invalid)); err == nil || strings.Contains(err.Error(), "not-a-real-credential") {
			t.Errorf("accepted or exposed invalid report: %s", invalid)
		}
	}
}
