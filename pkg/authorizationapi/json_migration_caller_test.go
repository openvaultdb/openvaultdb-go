package authorizationapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// Frozen old production scanner and entry point; no legacy codec remains active.
func migrationOldDecodeStrict(data []byte, target any) error {
	if len(data) == 0 || len(data) > MaxRequestBytes || !utf8.Valid(data) {
		return fmt.Errorf("invalid request size or encoding")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	nodes := 0
	if err := migrationOldScan(d, 0, &nodes); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	var shape any
	_ = json.Unmarshal(data, &shape)
	if err := validateShape(shape, reflect.TypeOf(target)); err != nil {
		return err
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}
	return nil
}

func migrationOldScan(d *json.Decoder, depth int, nodes *int) error {
	*nodes++
	if depth > 32 || *nodes > 16384 {
		return fmt.Errorf("request structure limit exceeded")
	}
	t, err := d.Token()
	if err != nil {
		return err
	}
	delim, container := t.(json.Delim)
	if !container {
		return nil
	}
	switch delim {
	case '{':
		keys := map[string]bool{}
		for d.More() {
			t, err := d.Token()
			if err != nil {
				return err
			}
			key, ok := t.(string)
			if !ok || keys[key] {
				return fmt.Errorf("duplicate or invalid object key")
			}
			keys[key] = true
			if err := migrationOldScan(d, depth+1, nodes); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := migrationOldScan(d, depth+1, nodes); err != nil {
				return err
			}
		}
	}
	_, err = d.Token()
	return err
}

func migrationErrorParity(t *testing.T, got, want error) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("error %v want %v", got, want)
	}
	if got == nil {
		return
	}
	if reflect.TypeOf(got) != reflect.TypeOf(want) || got.Error() != want.Error() {
		t.Fatalf("error %T:%v want %T:%v", got, got, want, want)
	}
	var a, b *json.SyntaxError
	if errors.As(got, &a) != errors.As(want, &b) || (a != nil && a.Offset != b.Offset) {
		t.Fatalf("syntax offsets %#v want %#v", a, b)
	}
}

func TestMigrationStrictCallerOracle(t *testing.T) {
	inputs := []string{`{"value":null,"items":[]}`, `{"value":{},"items":[9007199254740993]}`, `{"value":1,"value":2,"items":[]}`, `{"VALUE":1,"items":[]}`, `{"value":1,"items":[],"unknown":1}`, `{"value":{"x":1,"\u0078":2},"items":[]}`, `{"value":1,"items":[]} {}`, `{"value":"\ud800","items":[]}`, strings.Repeat("[", 33) + "}", strings.Repeat(`{"x":`, 33) + "]"}
	doc := `{"value":{"unicode":"é😀","n":9007199254740993},"items":[null,true]}`
	for i := 0; i <= len(doc); i++ {
		inputs = append(inputs, doc[:i])
	}
	for _, raw := range inputs {
		var got, want struct {
			Value json.RawMessage `json:"value"`
			Items []any           `json:"items"`
		}
		ge := DecodeStrict([]byte(raw), &got)
		we := migrationOldDecodeStrict([]byte(raw), &want)
		migrationErrorParity(t, ge, we)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%q value %#v want %#v", raw, got, want)
		}
	}
}
