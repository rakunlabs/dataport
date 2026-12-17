package server

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
)

// recordWriter writes the documents or keys of an export, each a JSON
// object, as a JSON array, NDJSON or CSV. CSV takes its columns from
// columns, or from the first record's top-level fields; values that are
// not text are written as JSON, and MongoDB's wrapped scalars such as
// {"$oid": "…"} as their value.
type recordWriter struct {
	w       io.Writer
	format  string
	columns []string
	limit   int64

	rows      int64
	truncated bool
	csv       *csv.Writer
	record    []string
}

// errRecordLimit stops an export once it wrote its rows.
var errRecordLimit = errors.New("export row limit reached")

func newRecordWriter(w io.Writer, format string, columns []string, limit int64) *recordWriter {
	return &recordWriter{w: w, format: format, columns: columns, limit: limit}
}

// write adds one record; it returns errRecordLimit, not written, past the
// limit.
func (rw *recordWriter) write(doc json.RawMessage) error {
	if rw.limit > 0 && rw.rows >= rw.limit {
		rw.truncated = true

		return errRecordLimit
	}

	rw.rows++

	switch rw.format {
	case "ndjson":
		if _, err := rw.w.Write(compactJSON(doc)); err != nil {
			return err
		}

		_, err := io.WriteString(rw.w, "\n")

		return err
	case "json":
		sep := ",\n  "
		if rw.rows == 1 {
			sep = "[\n  "
		}

		if _, err := io.WriteString(rw.w, sep); err != nil {
			return err
		}

		_, err := rw.w.Write(compactJSON(doc))

		return err
	}

	return rw.writeCSV(doc)
}

func (rw *recordWriter) writeCSV(doc json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(doc, &fields); err != nil {
		fields = map[string]json.RawMessage{"value": doc}
	}

	if rw.csv == nil {
		rw.csv = csv.NewWriter(rw.w)

		if len(rw.columns) == 0 {
			rw.columns = fieldOrder(doc)
		}

		rw.record = make([]string, len(rw.columns))

		if err := rw.csv.Write(rw.columns); err != nil {
			return err
		}
	}

	for i, c := range rw.columns {
		rw.record[i] = csvCell(fieldAt(fields, c))
	}

	return rw.csv.Write(rw.record)
}

// close ends the file: the closing bracket of an array, the last CSV line.
func (rw *recordWriter) close() error {
	switch rw.format {
	case "json":
		end := "\n]\n"
		if rw.rows == 0 {
			end = "[]\n"
		}

		_, err := io.WriteString(rw.w, end)

		return err
	case "csv":
		if rw.csv == nil {
			// No record: the header alone, when the columns are known.
			if len(rw.columns) == 0 {
				return nil
			}

			rw.csv = csv.NewWriter(rw.w)
			if err := rw.csv.Write(rw.columns); err != nil {
				return err
			}
		}

		rw.csv.Flush()

		return rw.csv.Error()
	}

	return nil
}

// fieldAt is a field by name, or by a dotted path such as address.city as
// projections name nested fields.
func fieldAt(fields map[string]json.RawMessage, name string) json.RawMessage {
	if v, ok := fields[name]; ok {
		return v
	}

	head, rest, nested := strings.Cut(name, ".")
	if !nested {
		return nil
	}

	var inner map[string]json.RawMessage
	if json.Unmarshal(fields[head], &inner) != nil {
		return nil
	}

	return fieldAt(inner, rest)
}

func compactJSON(doc json.RawMessage) []byte {
	var b bytes.Buffer
	if json.Compact(&b, doc) != nil {
		return doc
	}

	return b.Bytes()
}

// fieldOrder is the top-level field names of a JSON object, in their order.
func fieldOrder(doc json.RawMessage) []string {
	dec := json.NewDecoder(bytes.NewReader(doc))

	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return []string{"value"}
	}

	var names []string

	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			break
		}

		name, _ := t.(string)
		names = append(names, name)

		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			break
		}
	}

	return names
}

// csvCell is a field as a CSV value.
func csvCell(v json.RawMessage) string {
	if len(v) == 0 || string(v) == "null" {
		return ""
	}

	var x any
	if json.Unmarshal(v, &x) != nil {
		return string(v)
	}

	// {"$oid": "…"}, {"$date": "…"}, {"$numberLong": "…"} and the like.
	if m, ok := x.(map[string]any); ok && len(m) == 1 {
		for k, inner := range m {
			if strings.HasPrefix(k, "$") {
				switch s := inner.(type) {
				case string:
					return s
				case float64:
					return strconv.FormatFloat(s, 'f', -1, 64)
				case map[string]any:
					// {"$date": {"$numberLong": "…"}}
					if len(s) == 1 {
						for k2, v2 := range s {
							if str, ok := v2.(string); ok && strings.HasPrefix(k2, "$") {
								return str
							}
						}
					}
				}
			}
		}
	}

	switch s := x.(type) {
	case string:
		return s
	case bool:
		return strconv.FormatBool(s)
	case float64:
		// Numbers as sent, so large integers keep their digits.
		return strings.TrimSpace(string(v))
	}

	return string(compactJSON(v))
}
