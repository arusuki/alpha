package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"unicode/utf8"
)

type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string                  { return e.Message }
func NewError(status int, message string) error { return &Error{status, message} }

func RequestBody(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, error) {
	raw, err := readJSONObject(w, r, 65536)
	defer clear(raw)
	if err != nil {
		return nil, err
	}
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil {
		return nil, NewError(400, "请求体必须是有效的 JSON 对象")
	}
	return value, nil
}

func readJSONObject(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != "application/json" {
		return nil, NewError(415, "请使用 application/json 请求")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var max *http.MaxBytesError
	if errors.As(err, &max) || len(raw) == 0 {
		return raw, NewError(413, fmt.Sprintf("请求体需在 1–%d 字节之间", limit))
	}
	if err != nil {
		return raw, NewError(400, "无法读取请求体")
	}
	if trimmed := bytes.TrimSpace(raw); !utf8.Valid(raw) || len(trimmed) == 0 || trimmed[0] != '{' {
		return raw, NewError(400, "请求体必须是有效的 JSON 对象")
	}
	return raw, nil
}

// DecodeBody applies the shared JSON request checks and rejects unknown fields.
func DecodeBody(w http.ResponseWriter, r *http.Request, target any) error {
	return DecodeBodyLimit(w, r, target, 65536)
}

// DecodeBodyLimit also accepts larger, bounded internal worker snapshots.
func DecodeBodyLimit(w http.ResponseWriter, r *http.Request, target any, limit int64) error {
	raw, err := readJSONObject(w, r, limit)
	defer clear(raw)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(target); err != nil {
		return NewError(400, "请求字段无效："+err.Error())
	}
	if d.Decode(&struct{}{}) != io.EOF {
		return NewError(400, "请求体必须是有效的 JSON 对象")
	}
	return nil
}

func WriteJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		status = 500
		body = []byte(`{"error":"服务内部错误"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

func SessionToken(r *http.Request) string {
	c, err := r.Cookie("project_alpha_session")
	if err != nil {
		return ""
	}
	return c.Value
}

func FieldString(value map[string]json.RawMessage, key string) string {
	var out string
	if json.Unmarshal(value[key], &out) != nil {
		return ""
	}
	return out
}

func JSONText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func String(v any) string {
	s, _ := v.(string)
	return s
}
