package facts

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"io"
	"strings"
)

func readDelimited(ctx context.Context, data []byte, comma rune, keyColumn string, emit func(Row) error) error {
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = comma
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	var headers []string
	rowNum := 0
	for {
		if rowNum&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if len(rec) == 0 {
			continue
		}
		if headers == nil {
			rec[0] = stripUTF8BOM(rec[0])
			if !hasNonEmptyString(rec) {
				continue
			}
			headers = make([]string, len(rec))
			for i, h := range rec {
				headers[i] = normalizeHeaderName(h, i)
			}
			continue
		}
		fields := make([]Field, 0, len(rec))
		for i, rawVal := range rec {
			val := strings.TrimSpace(rawVal)
			if val == "" {
				continue
			}
			var attr string
			if i < len(headers) {
				attr = headers[i]
			} else {
				attr = normalizeHeaderName("", i)
			}
			fields = append(fields, Field{Attr: attr, Value: val})
		}
		if len(fields) == 0 {
			continue
		}
		rowNum++
		row := Row{
			RowNum:    rowNum,
			SubjectID: resolveSubjectID(fields, keyColumn, rowNum),
			Fields:    fields,
		}
		if err := emit(row); err != nil {
			return err
		}
	}
	return nil
}

func hasNonEmptyString(ss []string) bool {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}
