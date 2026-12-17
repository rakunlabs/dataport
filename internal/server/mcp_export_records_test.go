package server

import (
	"bytes"
	"encoding/json"
	"testing"
)

// Records become CSV with Extended JSON scalars flattened, nested fields
// found by their dotted names and big numbers kept whole; JSON and NDJSON
// stay valid at a row limit and with no record at all.
func TestRecordWriter(t *testing.T) {
	docs := []string{
		`{"_id": {"$oid": "65f0"}, "n": 12345678901234567890, "at": {"$date": {"$numberLong": "1700000000000"}}, "a": {"b": "x"}, "ok": true}`,
		`{"_id": {"$oid": "65f1"}, "n": 1.5, "extra": 1}`,
		`{"_id": {"$oid": "65f2"}}`,
	}

	write := func(format string, columns []string, limit int64, docs []string) (string, *recordWriter) {
		t.Helper()

		var b bytes.Buffer

		rw := newRecordWriter(&b, format, columns, limit)

		for _, d := range docs {
			if err := rw.write(json.RawMessage(d)); err != nil {
				break
			}
		}

		if err := rw.close(); err != nil {
			t.Fatal(err)
		}

		return b.String(), rw
	}

	if out, _ := write("csv", nil, 0, docs); out != "_id,n,at,a,ok\n65f0,12345678901234567890,1700000000000,\"{\"\"b\"\":\"\"x\"\"}\",true\n65f1,1.5,,,\n65f2,,,,\n" {
		t.Fatalf("csv: %q", out)
	}

	if out, _ := write("csv", []string{"_id", "a.b"}, 0, docs[:1]); out != "_id,a.b\n65f0,x\n" {
		t.Fatalf("dotted column: %q", out)
	}

	out, rw := write("json", nil, 2, docs)

	var list []map[string]any
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 2 || !rw.truncated {
		t.Fatalf("json: %v %q", err, out)
	}

	if out, _ := write("json", nil, 0, nil); out != "[]\n" {
		t.Fatalf("empty json: %q", out)
	}

	if out, _ := write("ndjson", nil, 0, docs[1:]); out != "{\"_id\":{\"$oid\":\"65f1\"},\"n\":1.5,\"extra\":1}\n{\"_id\":{\"$oid\":\"65f2\"}}\n" {
		t.Fatalf("ndjson: %q", out)
	}

	if out, _ := write("csv", []string{"key", "value"}, 0, nil); out != "key,value\n" {
		t.Fatalf("empty csv with columns: %q", out)
	}
}
