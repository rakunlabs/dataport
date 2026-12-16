package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/store"
)

// Tools for document database connections such as MongoDB (kind "document"
// in dataport_list_connections). They follow the agent access of the SQL
// tools: reads by default, writes where the user allows them, and the
// user's confirmation on production connections.

const docJSONHint = "MongoDB Extended JSON, as mongosh writes it: {\"_id\": {\"$oid\": \"…\"}}, {\"at\": {\"$gte\": {\"$date\": \"2026-01-01T00:00:00Z\"}}}. " +
	"On DynamoDB, items are plain JSON with sets as {\"$SS\": […]} and binary as {\"$B\": \"base64\"}; filters are PartiQL conditions such as " +
	"\"status = 'open' AND total > 10\" or an object of attributes to match; items are written and deleted by their primary key"

type docCollectionIn struct {
	connectionIn

	Database   string `json:"database,omitempty" jsonschema:"database of the collection, from dataport_document_collections; may be left out when the connection names one"`
	Collection string `json:"collection" jsonschema:"collection name from dataport_document_collections"`
}

func (in docCollectionIn) ref() datastore.DocRef {
	return datastore.DocRef{Database: in.Database, Collection: in.Collection}
}

type docCollectionsOut struct {
	Connection  string                    `json:"connection"`
	Collections []datastore.DocCollection `json:"collections"`
}

type docDescribeOut struct {
	Connection string                   `json:"connection"`
	Collection *datastore.DocCollection `json:"collection"`
}

type docFindIn struct {
	docCollectionIn

	Filter     any    `json:"filter,omitempty" jsonschema:"query filter: on MongoDB an object in Extended JSON, such as {\"status\": \"active\", \"age\": {\"$gt\": 30}}; on DynamoDB a PartiQL condition string, such as \"status = 'active' AND age > 30\", or an object of attributes to match; omit for every document"`
	Projection any    `json:"projection,omitempty" jsonschema:"fields to return, such as {\"name\": 1, \"email\": 1}"`
	Sort       any    `json:"sort,omitempty" jsonschema:"sort object, such as {\"created\": -1}; not on DynamoDB"`
	Limit      int    `json:"limit,omitempty" jsonschema:"documents to return, default 50, at most 1000"`
	Cursor     string `json:"cursor,omitempty" jsonschema:"next of the previous page; omit for the first page"`
}

type docFindOut struct {
	Connection string `json:"connection"`
	Collection string `json:"collection"`
	Documents  []any  `json:"documents"`
	// Next continues the listing; empty after the last page.
	Next string `json:"next"`
}

type docCountIn struct {
	docCollectionIn

	Filter any `json:"filter,omitempty" jsonschema:"query filter object, as for dataport_document_find"`
}

type docCountOut struct {
	Connection string `json:"connection"`
	Collection string `json:"collection"`
	Count      int64  `json:"count"`
}

type docAggregateIn struct {
	docCollectionIn

	Pipeline []any `json:"pipeline" jsonschema:"aggregation pipeline: an array of stage objects such as [{\"$match\": {…}}, {\"$group\": {…}}]; $out and $merge write and need write access"`
	Limit    int   `json:"limit,omitempty" jsonschema:"documents to return, default 50, at most 1000"`
}

type docAggregateOut struct {
	Connection string `json:"connection"`
	Collection string `json:"collection"`
	Documents  []any  `json:"documents"`
}

type docStatementIn struct {
	connectionIn

	Statement string `json:"statement" jsonschema:"one PartiQL statement, such as SELECT * FROM \"orders\" WHERE \"status\" = 'open'; INSERT, UPDATE and DELETE write"`
	Cursor    string `json:"cursor,omitempty" jsonschema:"next of the previous page; omit for the first page"`
	Limit     int    `json:"limit,omitempty" jsonschema:"items to return, default 50, at most 1000"`
}

type docInsertIn struct {
	docCollectionIn

	Documents []map[string]any `json:"documents" jsonschema:"documents to insert, at most 1000; without _id the database makes one"`
}

type docUpdateIn struct {
	docCollectionIn

	Filter  map[string]any `json:"filter" jsonschema:"filter of the documents to change"`
	Update  any            `json:"update,omitempty" jsonschema:"update operators such as {\"$set\": {\"status\": \"done\"}}, or an update pipeline array; give this or replacement"`
	Replace map[string]any `json:"replacement,omitempty" jsonschema:"a whole new document for the first match; give this or update"`
	Many    bool           `json:"many,omitempty" jsonschema:"change every match instead of the first"`
}

type docDeleteIn struct {
	docCollectionIn

	Filter map[string]any `json:"filter" jsonschema:"filter of the documents to delete"`
	Many   bool           `json:"many,omitempty" jsonschema:"delete every match instead of the first"`
}

type docWriteOut struct {
	Connection  string `json:"connection"`
	Collection  string `json:"collection"`
	InsertedIDs []any  `json:"inserted_ids,omitempty"`
	Matched     int64  `json:"matched"`
	Modified    int64  `json:"modified"`
	Deleted     int64  `json:"deleted"`
}

// The tools' output schema comes from the Go types, where raw JSON would
// read as bytes; documents go out as plain values instead.
func plain(list []json.RawMessage) []any {
	out := make([]any, len(list))
	for i, r := range list {
		_ = json.Unmarshal(r, &out[i])
	}

	return out
}

func writeOut(g *store.Grant, ref datastore.DocRef, r *datastore.WriteResult) docWriteOut {
	return docWriteOut{Connection: g.Connection.Name, Collection: ref.String(), InsertedIDs: plain(r.InsertedIDs),
		Matched: r.Matched, Modified: r.Modified, Deleted: r.Deleted}
}

// mcpDocument is mcpGrant for the document tools, with the connection's
// client, which the tool closes.
func (s *Server) mcpDocument(ctx context.Context, req *mcp.CallToolRequest, name string) (*store.Grant, datastore.DocumentStore, *mcpCaller, error) {
	g, password, caller, err := s.mcpGrant(ctx, req, name)
	if err != nil {
		return nil, nil, nil, err
	}

	d, err := s.documentStore(g, password)
	if errors.Is(err, errNotDocument) {
		return nil, nil, nil, fmt.Errorf("connection %q is not a document database; %s", g.Connection.Name, toolsFor(g.Connection.DBType))
	}

	if err != nil {
		return nil, nil, nil, mcpEngineError(err)
	}

	return g, d, caller, nil
}

// rawArgs are a tool call's arguments as the client sent them. The SDK
// reads them into Go values, where every number becomes a float64: an
// int64 id beyond 2^53 or a whole double such as 10.0 would change on the
// way to the database. Documents and filters are read from here instead.
func rawArgs(req *mcp.CallToolRequest) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if req != nil && req.Params != nil {
		_ = json.Unmarshal(req.Params.Arguments, &m)
	}

	return m
}

// rawArg is one argument as sent, or nil when it is missing or null.
func rawArg(args map[string]json.RawMessage, name string) json.RawMessage {
	v := args[name]
	if len(v) == 0 || string(v) == "null" {
		return nil
	}

	return v
}

func optionalJSON(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}

	return json.Marshal(v)
}

func (s *Server) registerDocumentTools(server *mcp.Server, readOnly bool) {
	closed := false
	destructive := true

	ro := func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed}
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_collections",
		Annotations: ro("List document collections"),
		Description: "List the collections of a document database connection (kind document in " + mcpToolPrefix + "list_connections), with their databases.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in connectionIn) (*mcp.CallToolResult, docCollectionsOut, error) {
		g, d, _, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docCollectionsOut{}, err
		}

		defer d.Close()

		ctx, cancel := s.externalContext(ctx, g.Connection)
		defer cancel()

		list, err := d.Collections(ctx)
		if err != nil {
			return nil, docCollectionsOut{}, mcpEngineError(err)
		}

		return nil, docCollectionsOut{Connection: g.Connection.Name, Collections: list}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_describe_collection",
		Annotations: ro("Describe a document collection"),
		Description: "Describe a collection: its estimated document count, indexes, and the top-level fields of a sample of documents with the types seen. " +
			"Call it before querying, to know the fields to filter on; documents need not all have the same fields.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in docCollectionIn) (*mcp.CallToolResult, docDescribeOut, error) {
		g, d, _, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docDescribeOut{}, err
		}

		defer d.Close()

		c, err := s.describeCollection(ctx, g, d, in.ref())
		if err != nil {
			return nil, docDescribeOut{}, mcpEngineError(err)
		}

		return nil, docDescribeOut{Connection: g.Connection.Name, Collection: c}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_find",
		Annotations: ro("Find documents"),
		Description: "Find documents of a collection with a filter, projection and sort, a page at a time. Pass next back as cursor for the following page. " +
			"Documents and filters are " + docJSONHint + ".",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in docFindIn) (*mcp.CallToolResult, docFindOut, error) {
		g, d, caller, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docFindOut{}, err
		}

		defer d.Close()

		args := rawArgs(req)
		fr := datastore.FindRequest{Limit: in.Limit, Cursor: in.Cursor,
			Filter: rawArg(args, "filter"), Projection: rawArg(args, "projection"), Sort: rawArg(args, "sort")}

		res, err := s.findDocuments(ctx, caller.user, g, d, in.ref(), fr, "mcp")
		if err != nil {
			return nil, docFindOut{}, mcpEngineError(err)
		}

		return nil, docFindOut{Connection: g.Connection.Name, Collection: in.ref().String(), Documents: plain(res.Documents), Next: res.Next}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_count",
		Annotations: ro("Count documents"),
		Description: "Count the documents of a collection a filter matches, or all of them.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in docCountIn) (*mcp.CallToolResult, docCountOut, error) {
		g, d, caller, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docCountOut{}, err
		}

		defer d.Close()

		filter := rawArg(rawArgs(req), "filter")

		n, err := s.countDocuments(ctx, caller.user, g, d, in.ref(), filter, "mcp")
		if err != nil {
			return nil, docCountOut{}, mcpEngineError(err)
		}

		return nil, docCountOut{Connection: g.Connection.Name, Collection: in.ref().String(), Count: n}, nil
	})

	// A pipeline may write with $out or $merge where the token may write.
	aggregateAnnotations := ro("Aggregate documents")
	if !readOnly {
		aggregateAnnotations = &mcp.ToolAnnotations{Title: "Aggregate documents", OpenWorldHint: &closed}
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_aggregate",
		Annotations: aggregateAnnotations,
		Description: "Run an aggregation pipeline on a collection, for grouping, joining ($lookup) and reshaping. Results are capped by limit. " +
			"Pipelines with $out or $merge write: they need a token that may write and write access for agents on the connection, " +
			"and on production connections the user confirms first.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in docAggregateIn) (*mcp.CallToolResult, docAggregateOut, error) {
		g, d, caller, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docAggregateOut{}, err
		}

		defer d.Close()

		pipeline := rawArg(rawArgs(req), "pipeline")

		writes, err := datastore.CheckPipeline(pipeline)
		if err != nil {
			return nil, docAggregateOut{}, err
		}

		if writes {
			if readOnly {
				return nil, docAggregateOut{}, errors.New("pipelines with $out or $merge write, and this token is read-only")
			}

			if err := s.mcpExternalWrite(ctx, req, caller, g, "documents", describeCall("aggregate", in.ref().String(), map[string]any{"pipeline": in.Pipeline}),
				datastore.ReplacesCollection(pipeline)); err != nil {
				return nil, docAggregateOut{}, err
			}
		}

		docs, err := s.aggregateDocuments(ctx, caller.user, g, d, in.ref(), pipeline, in.Limit, "mcp")
		if err != nil {
			return nil, docAggregateOut{}, mcpEngineError(err)
		}

		return nil, docAggregateOut{Connection: g.Connection.Name, Collection: in.ref().String(), Documents: plain(docs)}, nil
	})

	statementAnnotations := ro("Run a PartiQL statement")
	if !readOnly {
		statementAnnotations = &mcp.ToolAnnotations{Title: "Run a PartiQL statement", DestructiveHint: &destructive, OpenWorldHint: &closed}
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_statement",
		Annotations: statementAnnotations,
		Description: "Run one PartiQL statement on a DynamoDB connection, a page at a time; pass next back as cursor. Quote names in double quotes " +
			"and strings in single quotes. SELECT reads; INSERT, UPDATE and DELETE need a token that may write and write access for agents on the " +
			"connection, and on production connections the user confirms first. A SELECT without a key condition reads the whole table.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in docStatementIn) (*mcp.CallToolResult, docFindOut, error) {
		g, d, caller, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docFindOut{}, err
		}

		defer d.Close()

		st, ok := d.(datastore.StatementStore)
		if !ok {
			return nil, docFindOut{}, fmt.Errorf("connection %q runs no statements; use %sdocument_find", g.Connection.Name, mcpToolPrefix)
		}

		if st.StatementWrites(in.Statement) {
			if readOnly {
				return nil, docFindOut{}, errors.New("this statement writes, and this token is read-only")
			}

			if err := s.mcpExternalWrite(ctx, req, caller, g, "items", in.Statement, false); err != nil {
				return nil, docFindOut{}, err
			}
		}

		res, err := s.runStatement(ctx, caller.user, g, st, datastore.StatementRequest{Statement: in.Statement, Cursor: in.Cursor, Limit: in.Limit}, "mcp")
		if err != nil {
			return nil, docFindOut{}, mcpEngineError(err)
		}

		return nil, docFindOut{Connection: g.Connection.Name, Documents: plain(res.Documents), Next: res.Next}, nil
	})

	if readOnly {
		return
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_insert",
		Annotations: &mcp.ToolAnnotations{Title: "Insert documents", OpenWorldHint: &closed},
		Description: "Insert documents into a collection. Needs write access for agents on the connection; on production connections the user " +
			"confirms first. Only write what the user asked for. Documents are " + docJSONHint + ".",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in docInsertIn) (*mcp.CallToolResult, docWriteOut, error) {
		g, d, caller, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docWriteOut{}, err
		}

		defer d.Close()

		var docs []json.RawMessage
		if err := json.Unmarshal(rawArg(rawArgs(req), "documents"), &docs); err != nil {
			return nil, docWriteOut{}, fmt.Errorf("%w: documents must be an array of objects", datastore.ErrBadRequest)
		}

		if err := datastore.CheckDocuments(docs); err != nil {
			return nil, docWriteOut{}, err
		}

		if err := s.mcpExternalWrite(ctx, req, caller, g, "documents", describeCall("insert", in.ref().String(), map[string]any{"documents": len(docs)}), false); err != nil {
			return nil, docWriteOut{}, err
		}

		res, err := s.insertDocuments(ctx, caller.user, g, d, in.ref(), docs, "mcp")
		if err != nil {
			return nil, docWriteOut{}, mcpEngineError(err)
		}

		return nil, writeOut(g, in.ref(), res), nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_update",
		Annotations: &mcp.ToolAnnotations{Title: "Update documents", DestructiveHint: &destructive, OpenWorldHint: &closed},
		Description: "Update the first document a filter matches, or every match with many, by update operators or a pipeline; or replace the first " +
			"match with a whole document. Updating many needs a filter. Needs write access for agents on the connection; on production " +
			"connections the user confirms first. Only change what the user asked for.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in docUpdateIn) (*mcp.CallToolResult, docWriteOut, error) {
		g, d, caller, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docWriteOut{}, err
		}

		defer d.Close()

		args := rawArgs(req)
		ur := datastore.UpdateRequest{Many: in.Many, Filter: rawArg(args, "filter"), Update: rawArg(args, "update"), Replace: rawArg(args, "replacement")}

		if err := datastore.CheckUpdate(&ur); err != nil {
			return nil, docWriteOut{}, err
		}

		what := describeCall("update", in.ref().String(), map[string]any{"filter": in.Filter, "update": in.Update, "replacement": in.Replace, "many": in.Many})
		if err := s.mcpExternalWrite(ctx, req, caller, g, "documents", what, false); err != nil {
			return nil, docWriteOut{}, err
		}

		res, err := s.updateDocuments(ctx, caller.user, g, d, in.ref(), ur, "mcp")
		if err != nil {
			return nil, docWriteOut{}, mcpEngineError(err)
		}

		return nil, writeOut(g, in.ref(), res), nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "document_delete",
		Annotations: &mcp.ToolAnnotations{Title: "Delete documents", DestructiveHint: &destructive, OpenWorldHint: &closed},
		Description: "Delete the first document a filter matches, or every match with many; deleting many needs a filter. Needs write access for agents " +
			"on the connection; on production connections the user confirms first. Only delete what the user asked for.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in docDeleteIn) (*mcp.CallToolResult, docWriteOut, error) {
		g, d, caller, err := s.mcpDocument(ctx, req, in.Connection)
		if err != nil {
			return nil, docWriteOut{}, err
		}

		defer d.Close()

		filter := rawArg(rawArgs(req), "filter")

		if err := datastore.CheckDocDelete(filter, in.Many); err != nil {
			return nil, docWriteOut{}, err
		}

		if err := s.mcpExternalWrite(ctx, req, caller, g, "documents", describeCall("delete", in.ref().String(), map[string]any{"filter": in.Filter, "many": in.Many}), false); err != nil {
			return nil, docWriteOut{}, err
		}

		res, err := s.deleteDocuments(ctx, caller.user, g, d, in.ref(), filter, in.Many, "mcp")
		if err != nil {
			return nil, docWriteOut{}, mcpEngineError(err)
		}

		return nil, writeOut(g, in.ref(), res), nil
	})
}
