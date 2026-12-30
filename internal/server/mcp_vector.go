package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// Tools for vector database connections (kind "vector" in
// dataport_list_connections). They follow the agent access of the SQL
// tools: reads by default, writes where the user allows them, and the
// user's confirmation on production connections.

type vectorCollectionIn struct {
	connectionIn

	Collection string `json:"collection" jsonschema:"collection name from dataport_vector_collections"`
}

type vectorCollectionsOut struct {
	Connection  string                 `json:"connection"`
	Collections []datastore.Collection `json:"collections"`
}

type vectorDescribeOut struct {
	Connection string                `json:"connection"`
	Collection *datastore.Collection `json:"collection"`
}

type vectorScrollIn struct {
	vectorCollectionIn

	Filter      any  `json:"filter,omitempty" jsonschema:"filter in the database's own form, by db_type: qdrant an object of must, should or must_not conditions; milvus a boolean expression string such as lang == \"en\"; elasticsearch and opensearch a query DSL object such as {\"term\": {\"lang\": \"en\"}}; chroma a where object such as {\"lang\": \"en\"}; pinecone a metadata filter such as {\"lang\": {\"$eq\": \"en\"}}"`
	Limit       int  `json:"limit,omitempty" jsonschema:"points to return, default 50, at most 1000"`
	Offset      any  `json:"offset,omitempty" jsonschema:"next_offset of the previous page; omit for the first page"`
	WithVectors bool `json:"with_vectors,omitempty" jsonschema:"also return the vectors, which are long; default false"`
}

type vectorScrollOut struct {
	Connection string            `json:"connection"`
	Collection string            `json:"collection"`
	Points     []datastore.Point `json:"points"`
	// NextOffset continues the listing; nil after the last page.
	NextOffset any `json:"next_offset"`
}

type vectorSearchIn struct {
	vectorCollectionIn

	Vector         []float64 `json:"vector,omitempty" jsonschema:"query vector, of the collection's vector size; give this or id"`
	ID             any       `json:"id,omitempty" jsonschema:"id of a stored point whose vector is the query; give this or vector"`
	Using          string    `json:"using,omitempty" jsonschema:"vector name, for collections with several named vectors"`
	Filter         any       `json:"filter,omitempty" jsonschema:"filter in the database's own form, by db_type: qdrant an object of must, should or must_not conditions; milvus a boolean expression string such as lang == \"en\"; elasticsearch and opensearch a query DSL object such as {\"term\": {\"lang\": \"en\"}}; chroma a where object such as {\"lang\": \"en\"}; pinecone a metadata filter such as {\"lang\": {\"$eq\": \"en\"}}"`
	Limit          int       `json:"limit,omitempty" jsonschema:"results to return, default 10, at most 1000"`
	ScoreThreshold *float64  `json:"score_threshold,omitempty" jsonschema:"leave out results scoring worse than this; on chroma scores are distances, so this is the largest distance kept"`
	WithVectors    bool      `json:"with_vectors,omitempty" jsonschema:"also return the vectors; default false"`
}

type vectorSearchOut struct {
	Connection string            `json:"connection"`
	Collection string            `json:"collection"`
	Points     []datastore.Point `json:"points"`
}

type vectorPointIn struct {
	ID      any            `json:"id" jsonschema:"unsigned integer or UUID string"`
	Vector  any            `json:"vector" jsonschema:"list of numbers, or an object of them by vector name"`
	Payload map[string]any `json:"payload,omitempty" jsonschema:"JSON payload stored with the point"`
}

type vectorUpsertIn struct {
	vectorCollectionIn

	Points []vectorPointIn `json:"points" jsonschema:"points to add or replace, at most 1000"`
}

type vectorDeleteIn struct {
	vectorCollectionIn

	IDs    []any `json:"ids,omitempty" jsonschema:"ids of the points to delete; give this or filter"`
	Filter any   `json:"filter,omitempty" jsonschema:"delete every point the filter matches, in the same form as for dataport_vector_scroll; give this or ids"`
}

type vectorWriteOut struct {
	Connection string `json:"connection"`
	Collection string `json:"collection"`
	Written    int    `json:"written,omitempty"`
	Deleted    bool   `json:"deleted,omitempty"`
}

// toolsFor tells an agent which tools serve a database type.
func toolsFor(dbType string) string {
	switch engine.KindOf(dbType) {
	case engine.KindVector:
		return "use the " + mcpToolPrefix + "vector_* tools"
	case engine.KindDocument:
		return "use the " + mcpToolPrefix + "document_* tools"
	case engine.KindKeyValue:
		return "use the " + mcpToolPrefix + "kv_* tools"
	case engine.KindHTTP:
		return "an HTTP API is only used by notebook cells: see request and sink in " + mcpToolPrefix + "save_notebook"
	}

	return "use " + mcpToolPrefix + "query"
}

func rawFilter(f any) (json.RawMessage, error) {
	if f == nil {
		return nil, nil
	}

	return json.Marshal(f)
}

// mcpVector is mcpGrant for the vector tools, with the connection's client.
func (s *Server) mcpVector(ctx context.Context, req *mcp.CallToolRequest, name string) (*store.Grant, datastore.VectorStore, *mcpCaller, error) {
	g, password, caller, err := s.mcpGrant(ctx, req, name)
	if err != nil {
		return nil, nil, nil, err
	}

	v, err := s.vectorStore(g, password)
	if errors.Is(err, errNotVector) {
		return nil, nil, nil, fmt.Errorf("connection %q is not a vector database; %s", g.Connection.Name, toolsFor(g.Connection.DBType))
	}

	if err != nil {
		return nil, nil, nil, mcpEngineError(err)
	}

	return g, v, caller, nil
}

// mcpExternalWrite checks that the agent may change the things (points,
// documents) of a database served outside the engine on g, asking the user
// on production connections.
func (s *Server) mcpExternalWrite(ctx context.Context, req *mcp.CallToolRequest, caller *mcpCaller, g *store.Grant, things, what string, ddl bool) error {
	mode, err := s.mcpMode(ctx, caller, g)
	if err != nil {
		return err
	}

	if !mode.AtLeast(store.MCPWrite) {
		return mcpAllows(mode, g, "")
	}

	if ddl && !mode.AtLeast(store.MCPDDL) {
		return fmt.Errorf("agents may change data but not the schema on connection %q; this replaces a whole collection", g.Connection.Name)
	}

	if g.Connection.Production {
		err := elicitConfirmation(ctx, req, fmt.Sprintf("Change %s on the production database %q?\n\n%s", things, g.Connection.Name, what), "Change on production")
		if err != nil && !canElicit(req) {
			return fmt.Errorf("%q is a production database; changes need the user's confirmation, which this MCP client cannot ask for", g.Connection.Name)
		}

		return err
	}

	return nil
}

func (s *Server) registerVectorTools(server *mcp.Server, readOnly bool) {
	closed := false
	destructive := true

	ro := func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed}
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "vector_collections",
		Annotations: ro("List vector collections"),
		Description: "List the collections of a vector database connection (kind vector in " + mcpToolPrefix + "list_connections).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in connectionIn) (*mcp.CallToolResult, vectorCollectionsOut, error) {
		g, v, _, err := s.mcpVector(ctx, req, in.Connection)
		if err != nil {
			return nil, vectorCollectionsOut{}, err
		}

		ctx, cancel := s.externalContext(ctx, g.Connection)
		defer cancel()

		list, err := v.Collections(ctx)
		if err != nil {
			return nil, vectorCollectionsOut{}, mcpEngineError(err)
		}

		return nil, vectorCollectionsOut{Connection: g.Connection.Name, Collections: list}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "vector_describe_collection",
		Annotations: ro("Describe a vector collection"),
		Description: "Describe a collection: its vectors (name, size, distance), point count and indexed payload fields with their types. " +
			"Call it before searching, to know the vector size and the fields to filter on.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in vectorCollectionIn) (*mcp.CallToolResult, vectorDescribeOut, error) {
		g, v, _, err := s.mcpVector(ctx, req, in.Connection)
		if err != nil {
			return nil, vectorDescribeOut{}, err
		}

		if err := checkCollection(in.Collection); err != nil {
			return nil, vectorDescribeOut{}, err
		}

		ctx, cancel := s.externalContext(ctx, g.Connection)
		defer cancel()

		c, err := v.Collection(ctx, in.Collection)
		if err != nil {
			return nil, vectorDescribeOut{}, mcpEngineError(err)
		}

		return nil, vectorDescribeOut{Connection: g.Connection.Name, Collection: c}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "vector_scroll",
		Annotations: ro("List points"),
		Description: "List the points of a collection with their payloads, optionally filtered, a page at a time. " +
			"Pass next_offset back as offset for the following page.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in vectorScrollIn) (*mcp.CallToolResult, vectorScrollOut, error) {
		g, v, caller, err := s.mcpVector(ctx, req, in.Connection)
		if err != nil {
			return nil, vectorScrollOut{}, err
		}

		filter, err := rawFilter(in.Filter)
		if err != nil {
			return nil, vectorScrollOut{}, err
		}

		res, err := s.scrollPoints(ctx, caller.user, g, v, in.Collection,
			datastore.ScrollRequest{Filter: filter, Limit: in.Limit, Offset: in.Offset, WithVectors: in.WithVectors}, "mcp")
		if err != nil {
			return nil, vectorScrollOut{}, mcpEngineError(err)
		}

		return nil, vectorScrollOut{Connection: g.Connection.Name, Collection: in.Collection, Points: res.Points, NextOffset: res.Next}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "vector_search",
		Annotations: ro("Similarity search"),
		Description: "Find the points nearest to a query vector, or to a stored point given by id, with their scores and payloads. " +
			"The vector must have the collection's size; dataport does not embed text.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in vectorSearchIn) (*mcp.CallToolResult, vectorSearchOut, error) {
		g, v, caller, err := s.mcpVector(ctx, req, in.Connection)
		if err != nil {
			return nil, vectorSearchOut{}, err
		}

		filter, err := rawFilter(in.Filter)
		if err != nil {
			return nil, vectorSearchOut{}, err
		}

		points, err := s.searchPoints(ctx, caller.user, g, v, in.Collection, datastore.SearchRequest{
			Vector: in.Vector, ID: in.ID, Using: in.Using, Filter: filter, Limit: in.Limit,
			ScoreThreshold: in.ScoreThreshold, WithVectors: in.WithVectors,
		}, "mcp")
		if err != nil {
			return nil, vectorSearchOut{}, mcpEngineError(err)
		}

		return nil, vectorSearchOut{Connection: g.Connection.Name, Collection: in.Collection, Points: points}, nil
	})

	if readOnly {
		return
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "vector_upsert",
		Annotations: &mcp.ToolAnnotations{Title: "Add or replace points", DestructiveHint: &destructive, OpenWorldHint: &closed},
		Description: "Add points to a collection, replacing those with the same id. Needs write access for agents on the connection; " +
			"on production connections the user confirms first. Only write what the user asked for.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in vectorUpsertIn) (*mcp.CallToolResult, vectorWriteOut, error) {
		g, v, caller, err := s.mcpVector(ctx, req, in.Connection)
		if err != nil {
			return nil, vectorWriteOut{}, err
		}

		points := make([]datastore.Point, len(in.Points))
		ids := make([]any, len(in.Points))

		for i, p := range in.Points {
			points[i] = datastore.Point{ID: p.ID, Vector: p.Vector, Payload: p.Payload}
			ids[i] = p.ID
		}

		if err := datastore.CheckPoints(points); err != nil {
			return nil, vectorWriteOut{}, err
		}

		if err := s.mcpExternalWrite(ctx, req, caller, g, "points", describeCall("upsert", in.Collection, map[string]any{"ids": ids}), false); err != nil {
			return nil, vectorWriteOut{}, err
		}

		n, err := s.upsertPoints(ctx, caller.user, g, v, in.Collection, points, "mcp")
		if err != nil {
			return nil, vectorWriteOut{}, mcpEngineError(err)
		}

		return nil, vectorWriteOut{Connection: g.Connection.Name, Collection: in.Collection, Written: n}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "vector_delete",
		Annotations: &mcp.ToolAnnotations{Title: "Delete points", DestructiveHint: &destructive, OpenWorldHint: &closed},
		Description: "Delete points of a collection by id, or every point a filter matches. Needs write access for agents on the " +
			"connection; on production connections the user confirms first. Only delete what the user asked for.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in vectorDeleteIn) (*mcp.CallToolResult, vectorWriteOut, error) {
		g, v, caller, err := s.mcpVector(ctx, req, in.Connection)
		if err != nil {
			return nil, vectorWriteOut{}, err
		}

		filter, err := rawFilter(in.Filter)
		if err != nil {
			return nil, vectorWriteOut{}, err
		}

		if err := datastore.CheckDelete(in.IDs, filter); err != nil {
			return nil, vectorWriteOut{}, err
		}

		if err := s.mcpExternalWrite(ctx, req, caller, g, "points", describeCall("delete", in.Collection, map[string]any{"ids": in.IDs, "filter": in.Filter}), false); err != nil {
			return nil, vectorWriteOut{}, err
		}

		if err := s.deletePoints(ctx, caller.user, g, v, in.Collection, in.IDs, filter, "mcp"); err != nil {
			return nil, vectorWriteOut{}, mcpEngineError(err)
		}

		return nil, vectorWriteOut{Connection: g.Connection.Name, Collection: in.Collection, Deleted: true}, nil
	})
}
