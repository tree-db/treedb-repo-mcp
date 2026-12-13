package jsoncodec_test

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func TestRawValue_AllSixTypes(t *testing.T) {
	input := `{
		"str_plain": "req-1",
		"str_escaped": "say \"hello\"\nline2\t\\slash\\\u00e9",
		"str_empty": "",
		"num_int": 42,
		"num_float": -3.14e2,
		"bool_true": true,
		"bool_false": false,
		"null_val": null,
		"obj_val": {"a": 1, "b": "x\"y"},
		"arr_val": [1, "two", null, true, {"k": "v"}]
	}`

	var stdMap map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &stdMap); err != nil {
		t.Fatalf("stdlib unmarshal: %v", err)
	}

	gotMap, err := jsoncodec.DecodeRawMap([]byte(input))
	if err != nil {
		t.Fatalf("DecodeRawMap: %v", err)
	}
	if len(gotMap) != len(stdMap) {
		t.Fatalf("key count mismatch: got %d want %d", len(gotMap), len(stdMap))
	}

	for k, wantRaw := range stdMap {
		gotRaw, ok := gotMap[k]
		if !ok {
			t.Fatalf("missing key %q", k)
		}
		if !json.Valid(gotRaw) {
			t.Fatalf("key %q produced invalid JSON: %s", k, string(gotRaw))
		}
		var wantVal, gotVal any
		if err := json.Unmarshal(wantRaw, &wantVal); err != nil {
			t.Fatalf("unmarshal want %q: %v", k, err)
		}
		if err := json.Unmarshal(gotRaw, &gotVal); err != nil {
			t.Fatalf("unmarshal got %q (%s): %v", k, string(gotRaw), err)
		}
		if !reflect.DeepEqual(gotVal, wantVal) {
			t.Fatalf("key %q semantic mismatch:\n got: %#v (%s)\nwant: %#v (%s)", k, gotVal, string(gotRaw), wantVal, string(wantRaw))
		}
	}

	// Also verify direct RawValue calls with unescaped Go string bytes (quotes/newlines/controls)
	direct := jsoncodec.RawValue([]byte("raw \"quoted\"\nline\t\x01"), jsonparser.String)
	if !json.Valid(direct) {
		t.Fatalf("direct RawValue invalid JSON: %s", string(direct))
	}
	var decodedDirect string
	if err := json.Unmarshal(direct, &decodedDirect); err != nil {
		t.Fatalf("unmarshal direct RawValue: %v", err)
	}
	if decodedDirect != "raw \"quoted\"\nline\t\x01" {
		t.Fatalf("direct RawValue decoded=%q", decodedDirect)
	}

	// Verify RawValue for Null always yields "null"
	if got := string(jsoncodec.RawValue(nil, jsonparser.Null)); got != "null" {
		t.Fatalf("RawValue(null) = %q, want null", got)
	}
}

func TestDecodeAny_ParityWithStdlib(t *testing.T) {
	cases := []string{
		`null`,
		`true`,
		`false`,
		`0`,
		`-12345.6789`,
		`"plain"`,
		`"escaped \"quote\" \n\t\\ \u0041 \u2603"`,
		`[]`,
		`{}`,
		`[1, "two", true, false, null, {"nested": [10, 20.5, {"deep\"key": "val"}]}]`,
		`{"empty_arr": [], "empty_obj": {}, "n": null, "b": false, "f": 1.25e-3}`,
	}
	for _, tc := range cases {
		var want any
		if err := json.Unmarshal([]byte(tc), &want); err != nil {
			t.Fatalf("stdlib unmarshal %s: %v", tc, err)
		}
		got, err := jsoncodec.DecodeAny([]byte(tc))
		if err != nil {
			t.Fatalf("DecodeAny(%s): %v", tc, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("DecodeAny(%s):\n got: %#v\nwant: %#v", tc, got, want)
		}
	}
}

func TestDecodeMap_AndTypedCollections(t *testing.T) {
	m, err := jsoncodec.DecodeMap([]byte(`{"a":1,"b":"hi","c":[true,null]}`))
	if err != nil {
		t.Fatalf("DecodeMap: %v", err)
	}
	if m["a"] != float64(1) || m["b"] != "hi" {
		t.Fatalf("unexpected map: %#v", m)
	}
	if nilMap, err := jsoncodec.DecodeMap([]byte(`null`)); err != nil || nilMap != nil {
		t.Fatalf("DecodeMap(null) = %v, %v", nilMap, err)
	}

	ss, err := jsoncodec.DecodeStringSlice([]byte(`["a","b\"c",""]`))
	if err != nil || !reflect.DeepEqual(ss, []string{"a", `b"c`, ""}) {
		t.Fatalf("DecodeStringSlice = %#v, %v", ss, err)
	}
	if nilSS, err := jsoncodec.DecodeStringSlice([]byte(`null`)); err != nil || nilSS != nil {
		t.Fatalf("DecodeStringSlice(null) = %v, %v", nilSS, err)
	}

	im, err := jsoncodec.DecodeIntMap([]byte(`{"x":1,"y":-2}`))
	if err != nil || !reflect.DeepEqual(im, map[string]int{"x": 1, "y": -2}) {
		t.Fatalf("DecodeIntMap = %#v, %v", im, err)
	}

	i64m, err := jsoncodec.DecodeInt64Map([]byte(`{"big":9223372036854775800}`))
	if err != nil || i64m["big"] != 9223372036854775800 {
		t.Fatalf("DecodeInt64Map = %#v, %v", i64m, err)
	}

	sm, err := jsoncodec.DecodeStringMap([]byte(`{"k":"v\n1"}`))
	if err != nil || sm["k"] != "v\n1" {
		t.Fatalf("DecodeStringMap = %#v, %v", sm, err)
	}

	fs, err := jsoncodec.DecodeFloat32Slice([]byte(`[0.5, -1.25, 3]`))
	if err != nil || !reflect.DeepEqual(fs, []float32{0.5, -1.25, 3}) {
		t.Fatalf("DecodeFloat32Slice = %#v, %v", fs, err)
	}
}

func TestDecodeTime_AndPtr(t *testing.T) {
	tNano := "2026-12-02T21:43:45.123456789Z"
	got, err := jsoncodec.DecodeTime([]byte(tNano), jsonparser.String)
	if err != nil {
		t.Fatalf("DecodeTime nano: %v", err)
	}
	want, _ := time.Parse(time.RFC3339Nano, tNano)
	if !got.Equal(want) {
		t.Fatalf("DecodeTime nano got %v want %v", got, want)
	}

	tSec := "2026-12-02T21:43:45+02:00"
	gotSec, err := jsoncodec.DecodeTime([]byte(tSec), jsonparser.String)
	if err != nil {
		t.Fatalf("DecodeTime sec: %v", err)
	}
	wantSec, _ := time.Parse(time.RFC3339, tSec)
	if !gotSec.Equal(wantSec) {
		t.Fatalf("DecodeTime sec got %v want %v", gotSec, wantSec)
	}

	if z, err := jsoncodec.DecodeTime([]byte("null"), jsonparser.Null); err != nil || !z.IsZero() {
		t.Fatalf("DecodeTime null = %v, %v", z, err)
	}
	if z, err := jsoncodec.DecodeTime([]byte(""), jsonparser.String); err != nil || !z.IsZero() {
		t.Fatalf("DecodeTime empty = %v, %v", z, err)
	}

	if p, err := jsoncodec.DecodeTimePtr([]byte("null"), jsonparser.Null); err != nil || p != nil {
		t.Fatalf("DecodeTimePtr null = %v, %v", p, err)
	}
	if p, err := jsoncodec.DecodeTimePtr([]byte(""), jsonparser.String); err != nil || p != nil {
		t.Fatalf("DecodeTimePtr empty = %v, %v", p, err)
	}
	p, err := jsoncodec.DecodeTimePtr([]byte(tNano), jsonparser.String)
	if err != nil || p == nil || !p.Equal(want) {
		t.Fatalf("DecodeTimePtr nano = %v, %v", p, err)
	}
	if _, err := jsoncodec.DecodeTime([]byte("not-a-time"), jsonparser.String); err == nil {
		t.Fatalf("expected error on invalid time string")
	}
}

func TestValid_ParityWithStdlib(t *testing.T) {
	cases := []string{
		`{}`,
		`[]`,
		`{"a": [1, 2.5e+3, -0, true, false, null, "x\"y\u0041"]}`,
		`  "hello"  `,
		``,
		`   `,
		`{`,
		`{"a": 1,}`,
		`{"a": 1} extra`,
		`[1, 2,]`,
		`01`,
		`-`,
		`1.`,
		`1e`,
		`tru`,
		`fals`,
		`nul`,
		`"unterminated`,
		"\"raw\nnewline\"",
		`"\u123"`,
		`"\x20"`,
		`{1: 2}`,
	}
	for _, tc := range cases {
		got := jsoncodec.Valid([]byte(tc))
		want := json.Valid([]byte(tc))
		if got != want {
			t.Errorf("Valid(%q) = %v, want %v", tc, got, want)
		}
	}
}

func TestEncodeHelpers_Parity(t *testing.T) {
	type sample struct {
		ID   jsoncodec.RawMessage `json:"id"`
		Name string               `json:"name"`
		N    int                  `json:"n"`
	}
	in := sample{ID: jsoncodec.RawMessage(`"req-1"`), Name: "a<b>c", N: 7}
	got, err := jsoncodec.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	want, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("stdlib Marshal: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Marshal mismatch:\n got: %s\nwant: %s", got, want)
	}

	gotInd, err := jsoncodec.MarshalIndent(in, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	wantInd, _ := json.MarshalIndent(in, "", "  ")
	if !bytes.Equal(gotInd, wantInd) {
		t.Fatalf("MarshalIndent mismatch:\n got: %s\nwant: %s", gotInd, wantInd)
	}

	var encBuf bytes.Buffer
	if err := jsoncodec.NewEncoder(&encBuf).Encode(in); err != nil {
		t.Fatalf("Encoder.Encode: %v", err)
	}
	if strings.TrimSpace(encBuf.String()) != string(want) {
		t.Fatalf("Encoder.Encode = %q, want %q", encBuf.String(), string(want))
	}

	var indBuf bytes.Buffer
	if err := jsoncodec.Indent(&indBuf, got, "", "  "); err != nil {
		t.Fatalf("Indent: %v", err)
	}
	if !bytes.Equal(indBuf.Bytes(), wantInd) {
		t.Fatalf("Indent mismatch:\n got: %s\nwant: %s", indBuf.Bytes(), wantInd)
	}

	var cmpBuf bytes.Buffer
	if err := jsoncodec.Compact(&cmpBuf, wantInd); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !bytes.Equal(cmpBuf.Bytes(), want) {
		t.Fatalf("Compact mismatch:\n got: %s\nwant: %s", cmpBuf.Bytes(), want)
	}
}
