package version

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

// PreviewContract 是 v51 升级器允许执行的最小能力声明。source_schema
// 指一键升级使用的来源库，不约束旧站手工首次安装过渡版的只读 CLI。
type PreviewContract struct {
	Protocol     int   `json:"protocol"`
	SourceSchema int64 `json:"source_schema"`
	TargetSchema int64 `json:"target_schema"`
}

func (c PreviewContract) supported() bool {
	return c.Protocol == 1 && c.SourceSchema == 51 && (c.TargetSchema == 51 || c.TargetSchema == 53)
}

func (c *PreviewContract) fields() map[string]any {
	return map[string]any{"protocol": &c.Protocol, "source_schema": &c.SourceSchema, "target_schema": &c.TargetSchema}
}

// 三种输入都是固定的扁平对象。普通 json.Unmarshal 会接受重复键、大小写
// 别名和 null；在预演闸门上这些都不能解释为合法的零值或「后一个覆盖前一个」。
func decodePreviewObject(raw []byte, fields map[string]any) bool {
	if !utf8.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	for d.More() {
		t, err := d.Token()
		key, ok := t.(string)
		if err != nil || !ok || fields[key] == nil {
			return false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, fields[key]) != nil {
			return false
		}
		delete(fields, key)
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') || len(fields) != 0 {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

// AcceptsPreviewMarker 在执行候选程序前，将包内声明与发行通道逐项核对。
// 未经指定的 latest 即使被误设为跨库版本，也不能通过过渡版的 51→51 限制。
func (r *Release) AcceptsPreviewMarker(raw []byte) bool {
	var marker PreviewContract
	return decodePreviewObject(raw, marker.fields()) && marker.supported() && marker == r.Preview &&
		(marker.TargetSchema == 51 || r.ChecksumsSHA256 != "")
}

var (
	ErrPreviewBlocked  = errors.New("migration preview blocked; review the candidate's read-only migration preview")
	ErrPreviewInvalid  = errors.New("invalid migration preview report")
	ErrPreviewMismatch = errors.New("migration preview protocol, version or database schema mismatch")
)

// PreviewBlock 只保留本版明确定义的阻断码，未知内容始终丢弃。
type PreviewBlock struct{ code string }

func (b *PreviewBlock) Error() string { return ErrPreviewBlocked.Error() + ": " + b.code }
func (b *PreviewBlock) Unwrap() error { return ErrPreviewBlocked }

// CheckPreviewReport 不传播候选输出、任意阻断文本或 JSON 解码错误（可能含凭证）。
func (r *Release) CheckPreviewReport(raw []byte) error {
	var report PreviewContract
	var tag string
	var ready bool
	var blockers []string
	fields := report.fields()
	fields["target_version"], fields["ready"], fields["blockers"] = &tag, &ready, &blockers
	if !decodePreviewObject(raw, fields) {
		return ErrPreviewInvalid
	}
	if report.Protocol != r.Preview.Protocol || report.TargetSchema != r.Preview.TargetSchema || tag != r.TagName {
		return ErrPreviewMismatch
	}
	if !ready {
		// 读取失败等阻断可能没有可用源版本，只展示受信枚举，不作为放行依据。
		for _, code := range blockers {
			switch code {
			case "database_missing", "database_read_failed", "invalid_database_config", "unsupported_database_driver",
				"invalid_ledger", "unknown_schema", "schema_too_new", "confirmation_not_applicable":
				return &PreviewBlock{code: code}
			}
		}
	}
	if !report.supported() || report != r.Preview {
		return ErrPreviewMismatch
	}
	if !ready || len(blockers) != 0 {
		return ErrPreviewBlocked
	}
	return nil
}
