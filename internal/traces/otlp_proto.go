package traces

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	pbWireVarint  = 0
	pbWireFixed64 = 1
	pbWireBytes   = 2
	pbWireFixed32 = 5

	maxProtoDepth = 32
)

var errInvalidProto = errors.New("traces: invalid OTLP protobuf")

// DecodeOTLPTracesProto decodes a wire-encoded OTLP ExportTraceServiceRequest
// into canonical SpanRecord entries, returning (validSpans, rejectedCount, err).
func DecodeOTLPTracesProto(raw []byte) ([]SpanRecord, int, error) {
	var out []SpanRecord
	var rejected int
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return nil, 0, err
		}
		pos += n
		if fieldNum == 1 && wireType == pbWireBytes {
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return nil, 0, err
			}
			pos += m
			if err := decodePBResourceSpans(msg, &out, &rejected); err != nil {
				return nil, 0, err
			}
			continue
		}
		skip, err := skipPBField(raw[pos:], wireType)
		if err != nil {
			return nil, 0, err
		}
		pos += skip
	}
	return out, rejected, nil
}

// DecodeOTLPLogsProto decodes a wire-encoded OTLP ExportLogsServiceRequest
// into canonical SpanRecord entries, returning (validSpans, rejectedCount, err).
func DecodeOTLPLogsProto(raw []byte) ([]SpanRecord, int, error) {
	var out []SpanRecord
	var rejected int
	seen := make(map[[32]byte]uint64)
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return nil, 0, err
		}
		pos += n
		if fieldNum == 1 && wireType == pbWireBytes {
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return nil, 0, err
			}
			pos += m
			if err := decodePBResourceLogs(msg, seen, &out, &rejected); err != nil {
				return nil, 0, err
			}
			continue
		}
		skip, err := skipPBField(raw[pos:], wireType)
		if err != nil {
			return nil, 0, err
		}
		pos += skip
	}
	return out, rejected, nil
}

// encodePBPartialSuccessResponse encodes an OTLP ExportTraceServiceResponse or
// ExportLogsServiceResponse (both have field 1 = partial_success submessage
// with field 1 = int64 rejected_count, field 2 = string error_message).
func encodePBPartialSuccessResponse(rejected int64, errMsg string) []byte {
	if rejected <= 0 && errMsg == "" {
		return nil
	}
	var sub []byte
	if rejected > 0 {
		sub = binary.AppendUvarint(sub, uint64(1<<3|pbWireVarint))
		sub = binary.AppendUvarint(sub, uint64(rejected))
	}
	if errMsg != "" {
		sub = binary.AppendUvarint(sub, uint64(2<<3|pbWireBytes))
		sub = binary.AppendUvarint(sub, uint64(len(errMsg)))
		sub = append(sub, errMsg...)
	}
	out := make([]byte, 0, 2+len(sub))
	out = binary.AppendUvarint(out, uint64(1<<3|pbWireBytes))
	out = binary.AppendUvarint(out, uint64(len(sub)))
	out = append(out, sub...)
	return out
}

func decodePBResourceSpans(raw []byte, out *[]SpanRecord, rejected *int) error {
	var resAttrs []otlpAttr
	var scopeSpansChunks [][]byte

	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return err
		}
		pos += n
		switch {
		case fieldNum == 1 && wireType == pbWireBytes:
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return err
			}
			pos += m
			resAttrs, err = decodePBResource(msg, resAttrs)
			if err != nil {
				return err
			}
		case fieldNum == 2 && wireType == pbWireBytes:
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return err
			}
			pos += m
			scopeSpansChunks = append(scopeSpansChunks, msg)
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return err
			}
			pos += skip
		}
	}

	resMeta := extractResourceMeta(resAttrs)
	for _, ss := range scopeSpansChunks {
		if err := decodePBScopeSpans(ss, resMeta, resAttrs, out, rejected); err != nil {
			return err
		}
	}
	return nil
}

func decodePBScopeSpans(raw []byte, resMeta otlpResourceMeta, resAttrs []otlpAttr, out *[]SpanRecord, rejected *int) error {
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return err
		}
		pos += n
		if fieldNum == 2 && wireType == pbWireBytes {
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return err
			}
			pos += m
			sp, err := decodePBSpan(msg)
			if err != nil {
				return err
			}
			rec, ok := normalizeSpan(resMeta, resAttrs, sp)
			if !ok {
				*rejected++
			} else {
				*out = append(*out, rec)
			}
			continue
		}
		skip, err := skipPBField(raw[pos:], wireType)
		if err != nil {
			return err
		}
		pos += skip
	}
	return nil
}

func decodePBSpan(raw []byte) (otlpSpan, error) {
	var sp otlpSpan
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return sp, err
		}
		pos += n
		switch {
		case fieldNum == 1 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			sp.TraceID = encodePBIDHex(b)
		case fieldNum == 2 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			sp.SpanID = encodePBIDHex(b)
		case fieldNum == 4 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			sp.ParentSpanID = encodePBIDHex(b)
		case fieldNum == 5 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			sp.Name = string(b)
		case fieldNum == 7 && wireType == pbWireFixed64:
			v, m, err := consumePBFixed64(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			sp.StartNs = int64(v)
		case fieldNum == 8 && wireType == pbWireFixed64:
			v, m, err := consumePBFixed64(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			sp.EndNs = int64(v)
		case fieldNum == 9 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			kv, err := decodePBKeyValue(b, 0)
			if err != nil {
				return sp, err
			}
			if kv.Key != "" {
				sp.Attrs = append(sp.Attrs, kv)
			}
		case fieldNum == 11 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			ev, err := decodePBEvent(b)
			if err != nil {
				return sp, err
			}
			sp.Events = append(sp.Events, ev)
		case fieldNum == 15 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sp, err
			}
			pos += m
			code, msg, err := decodePBStatus(b)
			if err != nil {
				return sp, err
			}
			sp.StatusCode = code
			sp.StatusMessage = msg
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return sp, err
			}
			pos += skip
		}
	}
	return sp, nil
}

func decodePBEvent(raw []byte) (otlpEvent, error) {
	var ev otlpEvent
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return ev, err
		}
		pos += n
		switch {
		case fieldNum == 2 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return ev, err
			}
			pos += m
			ev.Name = string(b)
		case fieldNum == 3 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return ev, err
			}
			pos += m
			kv, err := decodePBKeyValue(b, 0)
			if err != nil {
				return ev, err
			}
			if kv.Key != "" {
				ev.Attrs = append(ev.Attrs, kv)
			}
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return ev, err
			}
			pos += skip
		}
	}
	return ev, nil
}

func decodePBStatus(raw []byte) (int, string, error) {
	var code int
	var msg string
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return 0, "", err
		}
		pos += n
		switch {
		case fieldNum == 2 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return 0, "", err
			}
			pos += m
			msg = string(b)
		case fieldNum == 3 && wireType == pbWireVarint:
			v, m, err := consumePBVarint(raw[pos:])
			if err != nil {
				return 0, "", err
			}
			pos += m
			code = int(v)
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return 0, "", err
			}
			pos += skip
		}
	}
	return code, msg, nil
}

func decodePBResourceLogs(raw []byte, seen map[[32]byte]uint64, out *[]SpanRecord, rejected *int) error {
	var resAttrs []otlpAttr
	var scopeLogsChunks [][]byte

	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return err
		}
		pos += n
		switch {
		case fieldNum == 1 && wireType == pbWireBytes:
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return err
			}
			pos += m
			resAttrs, err = decodePBResource(msg, resAttrs)
			if err != nil {
				return err
			}
		case fieldNum == 2 && wireType == pbWireBytes:
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return err
			}
			pos += m
			scopeLogsChunks = append(scopeLogsChunks, msg)
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return err
			}
			pos += skip
		}
	}

	resMeta := extractResourceMeta(resAttrs)
	for _, sl := range scopeLogsChunks {
		if err := decodePBScopeLogs(sl, resMeta, resAttrs, seen, out, rejected); err != nil {
			return err
		}
	}
	return nil
}

func decodePBScopeLogs(raw []byte, resMeta otlpResourceMeta, resAttrs []otlpAttr, seen map[[32]byte]uint64, out *[]SpanRecord, rejected *int) error {
	var scope otlpScope
	var logRecordChunks [][]byte
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return err
		}
		pos += n
		switch {
		case fieldNum == 1 && wireType == pbWireBytes:
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return err
			}
			pos += m
			scope, err = decodePBScope(msg)
			if err != nil {
				return err
			}
		case fieldNum == 2 && wireType == pbWireBytes:
			msg, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return err
			}
			pos += m
			logRecordChunks = append(logRecordChunks, msg)
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return err
			}
			pos += skip
		}
	}
	for _, msg := range logRecordChunks {
		lr, err := decodePBLogRecord(msg)
		if err != nil {
			return err
		}
		rec, ok := normalizeLogRecord(resMeta, resAttrs, scope, lr, seen)
		if !ok {
			*rejected++
		} else {
			*out = append(*out, rec)
		}
	}
	return nil
}

func decodePBScope(raw []byte) (otlpScope, error) {
	var sc otlpScope
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return sc, err
		}
		pos += n
		switch {
		case fieldNum == 1 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sc, err
			}
			pos += m
			sc.Name = string(b)
		case fieldNum == 2 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sc, err
			}
			pos += m
			sc.Version = string(b)
		case fieldNum == 3 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return sc, err
			}
			pos += m
			kv, err := decodePBKeyValue(b, 0)
			if err != nil {
				return sc, err
			}
			if kv.Key != "" {
				sc.Attrs = append(sc.Attrs, kv)
			}
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return sc, err
			}
			pos += skip
		}
	}
	return sc, nil
}

func decodePBLogRecord(raw []byte) (otlpLogRecord, error) {
	var lr otlpLogRecord
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return lr, err
		}
		pos += n
		switch {
		case fieldNum == 1 && wireType == pbWireFixed64:
			v, m, err := consumePBFixed64(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			lr.TimeNs = int64(v)
		case fieldNum == 2 && wireType == pbWireVarint:
			v, m, err := consumePBVarint(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			lr.SeverityNumber = int(v)
		case fieldNum == 3 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			lr.SeverityText = string(b)
		case fieldNum == 5 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			val, err := decodePBAnyValue(b, 0)
			if err != nil {
				return lr, err
			}
			lr.BodyVal = val
			lr.Body = val.asString()
		case fieldNum == 6 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			kv, err := decodePBKeyValue(b, 0)
			if err != nil {
				return lr, err
			}
			if kv.Key != "" {
				lr.Attrs = append(lr.Attrs, kv)
			}
		case fieldNum == 9 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			lr.TraceID = encodePBIDHex(b)
		case fieldNum == 10 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			lr.SpanID = encodePBIDHex(b)
		case fieldNum == 11 && wireType == pbWireFixed64:
			v, m, err := consumePBFixed64(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			lr.ObservedTimeNs = int64(v)
		case fieldNum == 12 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return lr, err
			}
			pos += m
			lr.EventName = string(b)
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return lr, err
			}
			pos += skip
		}
	}
	return lr, nil
}

func decodePBResource(raw []byte, dst []otlpAttr) ([]otlpAttr, error) {
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return nil, err
		}
		pos += n
		if fieldNum == 1 && wireType == pbWireBytes {
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return nil, err
			}
			pos += m
			kv, err := decodePBKeyValue(b, 0)
			if err != nil {
				return nil, err
			}
			if kv.Key != "" {
				dst = append(dst, kv)
			}
			continue
		}
		skip, err := skipPBField(raw[pos:], wireType)
		if err != nil {
			return nil, err
		}
		pos += skip
	}
	return dst, nil
}

func decodePBKeyValue(raw []byte, depth int) (otlpAttr, error) {
	if depth > maxProtoDepth {
		return otlpAttr{}, fmt.Errorf("%w: max nesting depth exceeded", errInvalidProto)
	}
	var kv otlpAttr
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return kv, err
		}
		pos += n
		switch {
		case fieldNum == 1 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return kv, err
			}
			pos += m
			kv.Key = string(b)
		case fieldNum == 2 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return kv, err
			}
			pos += m
			val, err := decodePBAnyValue(b, depth+1)
			if err != nil {
				return kv, err
			}
			kv.Kind = val.Kind
			kv.StrVal = val.StrVal
			kv.IntVal = val.IntVal
			kv.FltVal = val.FltVal
			kv.BoolVal = val.BoolVal
			kv.StrSlice = val.StrSlice
			kv.ArrayVals = val.ArrayVals
			kv.KVVals = val.KVVals
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return kv, err
			}
			pos += skip
		}
	}
	return kv, nil
}

func decodePBAnyValue(raw []byte, depth int) (otlpAttr, error) {
	if depth > maxProtoDepth {
		return otlpAttr{}, fmt.Errorf("%w: max nesting depth exceeded", errInvalidProto)
	}
	var val otlpAttr
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return val, err
		}
		pos += n
		switch {
		case fieldNum == 1 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return val, err
			}
			pos += m
			val.Kind = otlpValString
			val.StrVal = string(b)
		case fieldNum == 2 && wireType == pbWireVarint:
			v, m, err := consumePBVarint(raw[pos:])
			if err != nil {
				return val, err
			}
			pos += m
			val.Kind = otlpValBool
			val.BoolVal = v != 0
		case fieldNum == 3 && wireType == pbWireVarint:
			v, m, err := consumePBVarint(raw[pos:])
			if err != nil {
				return val, err
			}
			pos += m
			val.Kind = otlpValInt
			val.IntVal = int64(v)
		case fieldNum == 4 && wireType == pbWireFixed64:
			v, m, err := consumePBFixed64(raw[pos:])
			if err != nil {
				return val, err
			}
			pos += m
			val.Kind = otlpValDouble
			val.FltVal = math.Float64frombits(v)
		case fieldNum == 5 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return val, err
			}
			pos += m
			arr, err := decodePBArrayValue(b, depth+1)
			if err != nil {
				return val, err
			}
			val = arr
		case fieldNum == 6 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return val, err
			}
			pos += m
			kvl, err := decodePBKVListValue(b, depth+1)
			if err != nil {
				return val, err
			}
			val = kvl
		case fieldNum == 7 && wireType == pbWireBytes:
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return val, err
			}
			pos += m
			val.Kind = otlpValBytes
			val.StrVal = base64.StdEncoding.EncodeToString(b)
		default:
			skip, err := skipPBField(raw[pos:], wireType)
			if err != nil {
				return val, err
			}
			pos += skip
		}
	}
	return val, nil
}

func decodePBArrayValue(raw []byte, depth int) (otlpAttr, error) {
	var elems []any
	var strs []string
	var arrayVals []otlpAttr
	allStrings := true
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return otlpAttr{}, err
		}
		pos += n
		if fieldNum == 1 && wireType == pbWireBytes {
			b, m, err := consumePBBytes(raw[pos:])
			if err != nil {
				return otlpAttr{}, err
			}
			pos += m
			item, err := decodePBAnyValue(b, depth+1)
			if err != nil {
				return otlpAttr{}, err
			}
			if item.Kind == otlpValString {
				strs = append(strs, item.StrVal)
			} else {
				allStrings = false
			}
			elems = append(elems, item.asAny())
			arrayVals = append(arrayVals, item)
			continue
		}
		skip, err := skipPBField(raw[pos:], wireType)
		if err != nil {
			return otlpAttr{}, err
		}
		pos += skip
	}
	b, _ := jsoncodec.Marshal(elems)
	out := otlpAttr{
		Kind:      otlpValArray,
		StrVal:    string(b),
		ArrayVals: arrayVals,
	}
	if allStrings && len(strs) > 0 {
		out.StrSlice = strs
	}
	return out, nil
}

func decodePBKVListValue(raw []byte, depth int) (otlpAttr, error) {
	m := make(map[string]any)
	var kvVals []otlpAttr
	pos := 0
	for pos < len(raw) {
		fieldNum, wireType, n, err := consumePBTag(raw[pos:])
		if err != nil {
			return otlpAttr{}, err
		}
		pos += n
		if fieldNum == 1 && wireType == pbWireBytes {
			b, sz, err := consumePBBytes(raw[pos:])
			if err != nil {
				return otlpAttr{}, err
			}
			pos += sz
			kv, err := decodePBKeyValue(b, depth+1)
			if err != nil {
				return otlpAttr{}, err
			}
			if kv.Key != "" {
				m[kv.Key] = kv.asAny()
				kvVals = append(kvVals, kv)
			}
			continue
		}
		skip, err := skipPBField(raw[pos:], wireType)
		if err != nil {
			return otlpAttr{}, err
		}
		pos += skip
	}
	b, _ := jsoncodec.Marshal(m)
	return otlpAttr{
		Kind:   otlpValKVList,
		StrVal: string(b),
		KVVals: kvVals,
	}, nil
}

func encodePBIDHex(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	allZero := true
	for _, c := range b {
		if c != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return ""
	}
	return hex.EncodeToString(b)
}

func consumePBTag(b []byte) (fieldNum int, wireType int, n int, err error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, 0, 0, fmt.Errorf("%w: truncated tag varint", errInvalidProto)
	}
	fieldNum = int(v >> 3)
	wireType = int(v & 0x7)
	if fieldNum <= 0 {
		return 0, 0, 0, fmt.Errorf("%w: invalid field number %d", errInvalidProto, fieldNum)
	}
	switch wireType {
	case pbWireVarint, pbWireFixed64, pbWireBytes, pbWireFixed32:
		return fieldNum, wireType, n, nil
	default:
		return 0, 0, 0, fmt.Errorf("%w: unsupported wire type %d", errInvalidProto, wireType)
	}
}

func consumePBVarint(b []byte) (uint64, int, error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, 0, fmt.Errorf("%w: truncated varint", errInvalidProto)
	}
	return v, n, nil
}

func consumePBFixed64(b []byte) (uint64, int, error) {
	if len(b) < 8 {
		return 0, 0, fmt.Errorf("%w: truncated fixed64", errInvalidProto)
	}
	return binary.LittleEndian.Uint64(b[:8]), 8, nil
}

func consumePBBytes(b []byte) ([]byte, int, error) {
	ln, n := binary.Uvarint(b)
	if n <= 0 {
		return nil, 0, fmt.Errorf("%w: truncated length varint", errInvalidProto)
	}
	if ln > uint64(len(b)-n) {
		return nil, 0, fmt.Errorf("%w: length %d exceeds remaining %d bytes", errInvalidProto, ln, len(b)-n)
	}
	end := n + int(ln)
	return b[n:end], end, nil
}

func skipPBField(b []byte, wireType int) (int, error) {
	switch wireType {
	case pbWireVarint:
		_, n, err := consumePBVarint(b)
		return n, err
	case pbWireFixed64:
		if len(b) < 8 {
			return 0, fmt.Errorf("%w: truncated fixed64", errInvalidProto)
		}
		return 8, nil
	case pbWireBytes:
		_, n, err := consumePBBytes(b)
		return n, err
	case pbWireFixed32:
		if len(b) < 4 {
			return 0, fmt.Errorf("%w: truncated fixed32", errInvalidProto)
		}
		return 4, nil
	default:
		return 0, fmt.Errorf("%w: invalid wire type %d", errInvalidProto, wireType)
	}
}
