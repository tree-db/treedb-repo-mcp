package facts

import (
	"context"
	"fmt"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
)

func readXLSX(ctx context.Context, path string, maxBytes int64, tableName, keyColumn string, emit func(Row) error) error {
	sheets, err := extract.ExtractXLSXSheets(ctx, path, maxBytes)
	if err != nil {
		return fmt.Errorf("facts: extract xlsx: %w", err)
	}
	if len(sheets) == 0 {
		return nil
	}

	var selected *extract.XLSXSheet
	want := strings.TrimSpace(tableName)
	if want != "" {
		for i := range sheets {
			if sheets[i].Name == want {
				selected = &sheets[i]
				break
			}
		}
		if selected == nil {
			for i := range sheets {
				if strings.EqualFold(sheets[i].Name, want) {
					selected = &sheets[i]
					break
				}
			}
		}
		if selected == nil {
			names := make([]string, len(sheets))
			for i, s := range sheets {
				names[i] = s.Name
			}
			return fmt.Errorf("facts: xlsx sheet %q not found (available: %s)", want, strings.Join(names, ", "))
		}
	} else {
		for i := range sheets {
			if len(sheets[i].Rows) > 0 {
				selected = &sheets[i]
				break
			}
		}
		if selected == nil {
			return nil
		}
	}

	if len(selected.Rows) < 2 {
		return nil
	}
	headerRow := selected.Rows[0]
	headers := make([]string, len(headerRow))
	for i, h := range headerRow {
		headers[i] = normalizeHeaderName(h, i)
	}

	rowNum := 0
	for _, rawRow := range selected.Rows[1:] {
		if rowNum&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		fields := make([]Field, 0, len(rawRow))
		for i, rawVal := range rawRow {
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
