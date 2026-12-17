package datastore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Exports read every document or key a request matches, past the page
// limits of the workspace, and hand each to a function as it arrives, so
// nothing is held in memory but the current page.

// ExportDocuments asks for every document of a collection a find or a
// pipeline matches.
type ExportDocuments struct {
	Ref        DocRef
	Filter     json.RawMessage
	Projection json.RawMessage
	Sort       json.RawMessage
	// Pipeline replaces the find with an aggregation; it may not write.
	Pipeline json.RawMessage
	// Statement replaces the find with a PartiQL SELECT, on DynamoDB.
	Statement string
}

// DocumentExporter is a document database that streams a whole result.
type DocumentExporter interface {
	ExportDocuments(ctx context.Context, req ExportDocuments, fn func(doc json.RawMessage) error) error
}

// CheckExportDocuments reports what is wrong with a document export before
// it is sent: a find, a pipeline that does not write, or a reading statement.
func CheckExportDocuments(req *ExportDocuments) error {
	given := 0

	if filterOf(req.Pipeline) != nil {
		given++
	}

	if strings.TrimSpace(req.Statement) != "" {
		given++
	}

	switch {
	case given > 1:
		return fmt.Errorf("%w: give a find, a pipeline or a statement, not several", ErrBadRequest)
	case strings.TrimSpace(req.Statement) != "":
		if len(req.Statement) > 1<<20 {
			return fmt.Errorf("%w: the statement is too long", ErrBadRequest)
		}

		if fields := strings.Fields(req.Statement); !strings.EqualFold(fields[0], "SELECT") {
			return fmt.Errorf("%w: only a SELECT statement can be exported", ErrBadRequest)
		}

		return nil
	}

	if err := CheckRef(req.Ref); err != nil {
		return err
	}

	if filterOf(req.Pipeline) != nil {
		writes, err := CheckPipeline(req.Pipeline)
		if err != nil {
			return err
		}

		if writes {
			return fmt.Errorf("%w: a pipeline with $out or $merge writes and cannot be exported", ErrBadRequest)
		}

		return nil
	}

	find := FindRequest{Filter: req.Filter, Projection: req.Projection, Sort: req.Sort}

	return CheckFind(&find)
}

// ExportKeys asks for every key of a database a scan matches, with its
// whole value.
type ExportKeys struct {
	DB      int
	Pattern string
	Type    string
}

// KeyValueExporter is a key-value database that streams keys with their
// values.
type KeyValueExporter interface {
	ExportKeys(ctx context.Context, req ExportKeys, fn func(v *KVValue) error) error
}

// MaxExportElements bounds the elements read of one hash, list, set, sorted
// set or stream in an export; a larger value is cut and marked truncated.
const MaxExportElements = 1 << 20

// MaxExportStringBytes bounds a string value read in an export.
const MaxExportStringBytes = 64 << 20

// CheckExportKeys reports what is wrong with a key export before it is sent.
func CheckExportKeys(req *ExportKeys) error {
	scan := ScanKeys{Pattern: req.Pattern, Type: req.Type}

	return CheckScan(&scan)
}
