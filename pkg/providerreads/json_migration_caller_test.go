package providerreads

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

// Frozen original entry point and parser retain exact caller-visible errors.
func migrationOldDecode(raw []byte) (Envelope, error) {
	if len(raw) > MaxMetadataBytes || !utf8.Valid(raw) {
		return Envelope{}, fmt.Errorf("invalid wire evidence size or Unicode")
	}
	if err := scalarEscapes(raw); err != nil {
		return Envelope{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := migrationOldReadJSON(decoder)
	if err != nil {
		return Envelope{}, err
	}
	if _, err = decoder.Token(); err != io.EOF {
		return Envelope{}, fmt.Errorf("extra JSON value")
	}
	if err = closedShape(value, reflect.TypeFor[Envelope]()); err != nil {
		return Envelope{}, err
	}
	var e Envelope
	decoder = json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(&e)
	return e, err
}
func migrationOldReadJSON(d *json.Decoder) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	if delim == '{' {
		out := map[string]any{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, err
			}
			k := key.(string)
			if _, ok := out[k]; ok {
				return nil, fmt.Errorf("duplicate JSON key")
			}
			out[k], err = migrationOldReadJSON(d)
			if err != nil {
				return nil, err
			}
		}
		_, err = d.Token()
		return out, err
	}
	out := []any{}
	for d.More() {
		v, err := migrationOldReadJSON(d)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	_, err = d.Token()
	return out, err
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

func TestMigrationEvidenceCallerOracle(t *testing.T) {
	raw, e := json.Marshal(fixture(t, syntheticPlan(t, "proxy")))
	if e != nil {
		t.Fatal(e)
	}
	inputs := []string{string(raw), string(raw) + " {}", `{"x":1,"x":2}`, `{"x":1,"\u0078":2}`, `{"x":]`, `[}`, strings.Replace(string(raw), `"format":`, `"FORMAT":`, 1), strings.Replace(string(raw), `"bytes":42`, `"bytes":42,"bytes":42`, 1), strings.Replace(string(raw), `synthetic-execution`, `\ud800`, 1)}
	for i := 0; i <= len(raw); i++ {
		inputs = append(inputs, string(raw[:i]))
	}
	for _, text := range inputs {
		got, ge := Decode([]byte(text))
		want, we := migrationOldDecode([]byte(text))
		migrationErrorParity(t, ge, we)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("evidence %q value differs", text)
		}
	}
}
