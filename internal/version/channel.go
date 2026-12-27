package version

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// 此附件由仓库发布者在核准非 latest 目标后上传到过渡版 latest，旧升级器
// 会忽略它。它绑定目标整份 checksums.txt，进而绑定所有平台归档及包内协议。
// 信任根仍是管理员配置的 GitHub 仓库和 HTTPS，而不是用户提交的标签或 URL。
const (
	updatePointerName       = "xmall-update-v51.json"
	TransitionArchivePrefix = "xmall_"
	NextArchivePrefix       = "xmall-next_"
)

// archiveChannel 拒绝混发，尤其不能在跨库目标上再附一个旧升级器可安装的别名。
func archiveChannel(r *Release, expected string) bool {
	for _, asset := range r.Assets {
		if !strings.HasSuffix(asset.Name, ".tar.gz") && !strings.HasSuffix(asset.Name, ".zip") {
			continue
		}
		for _, prefix := range []string{TransitionArchivePrefix, NextArchivePrefix} {
			if strings.HasPrefix(asset.Name, prefix) && (prefix != expected || !strings.HasPrefix(asset.Name, prefix+r.TagName+"_")) {
				return false
			}
		}
	}
	return true
}

var errUpdatePointer = errors.New("missing or invalid v51 update pointer data")

func stableTransitionTag(tag string) bool {
	v, err := parseSemver(tag)
	if err != nil || len(v.prerelease) != 0 || tag != "v"+strings.Join(v.core[:], ".") {
		return false
	}
	// v1.6.0 is the first public transition release; v1.5.0 and older are not.
	const first = "v1.6.0"
	newer, err := IsNewerVersion(tag, first)
	return err == nil && (newer || tag == first)
}

func selectCompatibleRelease(ctx context.Context, repository string, latest *Release) (*Release, error) {
	if !archiveChannel(latest, TransitionArchivePrefix) {
		return nil, errUpdatePointer
	}
	var pointer *Asset
	for i := range latest.Assets {
		if latest.Assets[i].Name != updatePointerName {
			continue
		}
		if pointer != nil {
			return nil, errUpdatePointer
		}
		pointer = &latest.Assets[i]
	}
	if pointer == nil {
		latest.Preview = PreviewContract{Protocol: 1, SourceSchema: 51, TargetSchema: 51}
		return latest, nil
	}
	body, err := fetchPointer(ctx, pointer.DownloadURL)
	if err != nil {
		return nil, err
	}
	var contract PreviewContract
	var anchor, target, digest string
	fields := contract.fields()
	fields["anchor_version"], fields["target_version"], fields["checksums_sha256"] = &anchor, &target, &digest
	if !decodePreviewObject(body, fields) || !contract.supported() || anchor != latest.TagName || !stableTransitionTag(target) {
		return nil, errUpdatePointer
	}
	if newer, err := IsNewerVersion(target, anchor); err != nil || !newer {
		return nil, errUpdatePointer
	}
	if b, err := hex.DecodeString(digest); err != nil || len(b) != sha256.Size {
		return nil, errUpdatePointer
	}
	candidate, err := fetchRelease(ctx, repository, "tags/"+target)
	if err != nil {
		return nil, err
	}
	prefix := TransitionArchivePrefix
	if contract.TargetSchema == 53 {
		prefix = NextArchivePrefix
	}
	if candidate.TagName != target || !archiveChannel(candidate, prefix) {
		return nil, errUpdatePointer
	}
	candidate.Preview, candidate.ChecksumsSHA256 = contract, digest
	return candidate, nil
}

// 初始地址已经由 fetchRelease 与仓库、标签、固定附件名称精确匹配。
func fetchPointer(ctx context.Context, rawURL string) ([]byte, error) {
	const maxPointerSize = 4096
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errUpdatePointer
	}
	req.Header.Set("User-Agent", releaseUserAgent)
	req.Header.Set("Accept", "application/octet-stream")
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errUpdatePointer
			}
			return ValidateDownloadURL(req.URL)
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errUpdatePointer
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errUpdatePointer
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPointerSize+1))
	if err != nil || len(body) > maxPointerSize {
		return nil, errUpdatePointer
	}
	return body, nil
}
