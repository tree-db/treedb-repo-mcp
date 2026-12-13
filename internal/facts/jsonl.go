package facts

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func readJSONL(ctx context.Context, data []byte, keyColumn string, emit func(Row) error) error {
	br := bufio.NewReader(bytes.NewReader(data))
	var scratch []byte
	rowNum := 0
	lineNo := 0

	for {
		if lineNo&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		lineNo++
		if lineNo == 1 {
			line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if trimmed[0] != '{' {
				return fmt.Errorf("facts: jsonl line %d: expected JSON object", lineNo)
			}
			var fields []Field
			var parseErr error
			err := jsonparser.ObjectEach(trimmed, func(key, value []byte, dataType jsonparser.ValueType, _ int) error {
				if dataType == jsonparser.Null {
					return nil
				}
				attr := strings.TrimSpace(string(key))
				if attr == "" {
					return nil
				}
				var val string
				switch dataType {
				case jsonparser.String:
					s, sErr := jsoncodec.String(value, dataType, &scratch)
					if sErr != nil {
						parseErr = sErr
						return sErr
					}
					val = strings.TrimSpace(s)
				case jsonparser.Number, jsonparser.Boolean, jsonparser.Object, jsonparser.Array:
					val = strings.TrimSpace(string(value))
				default:
					return nil
				}
				if val == "" {
					return nil
				}
				fields = append(fields, Field{Attr: attr, Value: val})
				return nil
			})
			if parseErr != nil {
				return fmt.Errorf("facts: jsonl line %d: %w", lineNo, parseErr)
			}
			if err != nil {
				return fmt.Errorf("facts: jsonl line %d: %w", lineNo, err)
			}
			if len(fields) > 0 {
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
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	return nil
}
