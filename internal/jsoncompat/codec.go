// Package jsoncompat preserves this SDK's existing JSON contracts using native
// codecs. It is internal and does not introduce public SDK types.
package jsoncompat

import (
	"bytes"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"reflect"
)

type RawMessage = jsonv1.RawMessage
type Number = jsonv1.Number
type Delim = jsonv1.Delim
type Token = jsonv1.Token
type UnsupportedValueError = jsonv1.UnsupportedValueError

func Marshal(value any) ([]byte, error) { return jsonv2.Marshal(value, jsonv1.DefaultOptionsV1()) }
func MarshalIndent(value any, prefix, indent string) ([]byte, error) {
	return jsonv2.Marshal(value, jsonv1.DefaultOptionsV1(), jsontext.WithIndentPrefix(prefix), jsontext.WithIndent(indent))
}
func Unmarshal(raw []byte, value any) error {
	return jsonv2.Unmarshal(raw, value, jsonv1.DefaultOptionsV1())
}
func Valid(raw []byte) bool { return jsontext.Value(raw).IsValid(jsonv1.DefaultOptionsV1()) }

// Native semantic callbacks retain nested interface-number identity without an
// exported replacement number type or conversion through float64.
var rawNumbers = jsonv2.WithUnmarshalers(jsonv2.UnmarshalFromFunc(unmarshalNumber))

func unmarshalNumber(d *jsontext.Decoder, v *any) error {
	if d.PeekKind() != '0' {
		return errors.ErrUnsupported
	}
	token, err := d.ReadToken()
	if err != nil {
		return err
	}
	*v = Number(token.String())
	return nil
}

type Decoder struct {
	dec            *jsontext.Decoder
	number, strict bool
	err            error
}

func NewDecoder(r io.Reader) *Decoder {
	if _, ok := r.(*bytes.Buffer); ok {
		r = struct{ io.Reader }{r}
	}
	return &Decoder{dec: jsontext.NewDecoder(r, jsonv1.DefaultOptionsV1())}
}
func (d *Decoder) UseNumber()             { d.number = true }
func (d *Decoder) DisallowUnknownFields() { d.strict = true }
func (d *Decoder) options() jsonv2.Options {
	opts := jsonv1.DefaultOptionsV1()
	if d.number {
		opts = jsonv2.JoinOptions(opts, rawNumbers)
	}
	if d.strict {
		opts = jsonv2.JoinOptions(opts, jsonv2.RejectUnknownMembers(true))
	}
	return opts
}
func (d *Decoder) Decode(value any) error {
	if d.err != nil {
		return d.err
	}
	raw, err := d.dec.ReadValue()
	if err != nil {
		var syntax *jsontext.SyntacticError
		if errors.As(err, &syntax) && errors.Is(err, io.ErrUnexpectedEOF) {
			d.err = io.ErrUnexpectedEOF
			return d.err
		}
		var discard RawMessage
		d.err = jsonv2.UnmarshalDecode(d.dec, &discard, jsonv1.DefaultOptionsV1())
		return d.err
	}
	// Decode's semantic errors historically use offsets relative to this value,
	// even after earlier Token or Decode calls consumed part of the stream.
	return jsonv2.Unmarshal(raw, value, d.options())
}
func (d *Decoder) More() bool {
	kind := d.dec.PeekKind()
	if kind != 0 {
		return kind != '}' && kind != ']'
	}
	// PeekKind hides errors. Preserve More's saved legacy syntax/reader error
	// for the following Token or Decode, using the supported semantic converter.
	if d.err == nil {
		var discard RawMessage
		d.err = jsonv2.UnmarshalDecode(d.dec, &discard, jsonv1.DefaultOptionsV1())
	}
	return d.err != io.EOF
}
func (d *Decoder) Token() (Token, error) {
	if d.err != nil {
		return nil, d.err
	}
	token, err := d.dec.ReadToken()
	if err != nil {
		// ReadToken and Decode historically distinguish incomplete tokens from a
		// separator followed by EOF. Let the semantic codec convert other syntax.
		var syntax *jsontext.SyntacticError
		if errors.As(err, &syntax) && errors.Is(err, io.ErrUnexpectedEOF) {
			if len(bytes.Trim(d.dec.UnreadBuffer(), " \t\r\n,:")) == 0 {
				return nil, io.EOF
			}
			return nil, io.ErrUnexpectedEOF
		}
		var discard RawMessage
		return nil, jsonv2.UnmarshalDecode(d.dec, &discard, jsonv1.DefaultOptionsV1())
	}
	switch token.Kind() {
	case '{', '}', '[', ']':
		return Delim(token.Kind()), nil
	case '"':
		return token.String(), nil
	case '0':
		if d.number {
			return Number(token.String()), nil
		}
		value, err := token.Float()
		if err != nil {
			return nil, &jsonv1.UnmarshalTypeError{Value: "number " + token.String(), Type: reflect.TypeFor[float64](), Offset: d.dec.InputOffset()}
		}
		return value, nil
	case 't':
		return true, nil
	case 'f':
		return false, nil
	default:
		return nil, nil
	}
}

type Encoder struct {
	writer         io.Writer
	prefix, indent string
	err            error
}

func NewEncoder(w io.Writer) *Encoder              { return &Encoder{writer: w} }
func (e *Encoder) SetIndent(prefix, indent string) { e.prefix = prefix; e.indent = indent }
func (e *Encoder) Encode(value any) error {
	if e.err != nil {
		return e.err
	}
	var data []byte
	var err error
	if e.prefix != "" || e.indent != "" {
		data, err = MarshalIndent(value, e.prefix, e.indent)
	} else {
		data, err = Marshal(value)
	}
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, e.err = e.writer.Write(data)
	return e.err
}
