package jsoncodec

import (
	"bytes"
	"io"

	goccyjson "github.com/goccy/go-json"
)

// RawMessage is a raw encoded JSON value backed by github.com/goccy/go-json.
type RawMessage = goccyjson.RawMessage

// Encoder writes JSON values to an output stream backed by github.com/goccy/go-json.
type Encoder = goccyjson.Encoder

// Marshal returns the JSON encoding of v using github.com/goccy/go-json.
func Marshal(v any) ([]byte, error) {
	return goccyjson.Marshal(v)
}

// MarshalIndent is like Marshal but applies Indent to format the output.
func MarshalIndent(v any, prefix, indent string) ([]byte, error) {
	return goccyjson.MarshalIndent(v, prefix, indent)
}

// NewEncoder returns a new Encoder that writes to w.
func NewEncoder(w io.Writer) *Encoder {
	return goccyjson.NewEncoder(w)
}

// Indent appends to dst an indented form of the JSON-encoded src.
func Indent(dst *bytes.Buffer, src []byte, prefix, indent string) error {
	return goccyjson.Indent(dst, src, prefix, indent)
}

// Compact appends to dst the JSON-encoded src with insignificant space characters elided.
func Compact(dst *bytes.Buffer, src []byte) error {
	return goccyjson.Compact(dst, src)
}
