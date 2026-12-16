package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/store"
)

// Tools for key-value database connections such as Redis (kind "keyvalue"
// in dataport_list_connections). They follow the agent access of the SQL
// tools: reads by default, writes where the user allows them, and the
// user's confirmation on production connections.

type kvIn struct {
	connectionIn

	DB *int `json:"db,omitempty" jsonschema:"database number; omit for the connection's own"`
}

type kvDatabasesOut struct {
	Connection string                 `json:"connection"`
	Databases  []datastore.KVDatabase `json:"databases"`
}

type kvScanIn struct {
	kvIn

	Pattern string `json:"pattern,omitempty" jsonschema:"glob of the keys, such as user:*; omit for every key"`
	Type    string `json:"type,omitempty" jsonschema:"keep only keys of this type: string, hash, list, set, zset or stream"`
	Cursor  string `json:"cursor,omitempty" jsonschema:"next of the previous page; omit for the first page"`
	Limit   int    `json:"limit,omitempty" jsonschema:"keys to return, default 100, at most 1000"`
}

type kvScanOut struct {
	Connection string              `json:"connection"`
	DB         int                 `json:"db"`
	Keys       []datastore.KeyInfo `json:"keys"`
	// Next continues the scan; empty after the last page.
	Next string `json:"next"`
}

type kvKeyIn struct {
	kvIn

	Key string `json:"key" jsonschema:"the key"`
}

type kvGetOut struct {
	Connection string             `json:"connection"`
	DB         int                `json:"db"`
	Value      *datastore.KVValue `json:"value"`
}

type kvCommandIn struct {
	kvIn

	Command string `json:"command" jsonschema:"a command line as redis-cli takes it, such as HGETALL user:1 or ZRANGE board 0 9 WITHSCORES; quote arguments with spaces"`
}

type kvCommandOut struct {
	Connection string `json:"connection"`
	DB         int    `json:"db"`
	Reply      any    `json:"reply"`
}

type kvSetIn struct {
	kvIn

	Key   string `json:"key" jsonschema:"the key"`
	Type  string `json:"type" jsonschema:"string, hash, list, set or zset"`
	Value any    `json:"value" jsonschema:"the whole value: a string; an object of string fields for a hash; an array of strings for a list or set; an array of {member, score} for a zset"`
	TTL   *int64 `json:"ttl,omitempty" jsonschema:"time to live in seconds; omit to keep the key's, 0 for none"`
	New   bool   `json:"new,omitempty" jsonschema:"refuse a key that exists, so nothing is replaced"`
}

type kvExpireIn struct {
	kvIn

	Key string `json:"key" jsonschema:"the key"`
	TTL int64  `json:"ttl" jsonschema:"time to live in seconds; 0 removes the expiry"`
}

type kvDeleteIn struct {
	kvIn

	Keys []string `json:"keys" jsonschema:"keys to delete, at most 1000"`
}

type kvWriteOut struct {
	Connection string `json:"connection"`
	DB         int    `json:"db"`
	OK         bool   `json:"ok"`
	Deleted    int64  `json:"deleted,omitempty"`
}

// mcpKeyValue is mcpGrant for the key-value tools, with the connection's
// client and the database asked for.
func (s *Server) mcpKeyValue(ctx context.Context, req *mcp.CallToolRequest, in kvIn) (*store.Grant, datastore.KeyValueStore, int, *mcpCaller, error) {
	g, password, caller, err := s.mcpGrant(ctx, req, in.Connection)
	if err != nil {
		return nil, nil, 0, nil, err
	}

	k, err := s.keyValueStore(g, password)
	if errors.Is(err, errNotKeyValue) {
		return nil, nil, 0, nil, fmt.Errorf("connection %q is not a key-value database; %s", g.Connection.Name, toolsFor(g.Connection.DBType))
	}

	if err != nil {
		return nil, nil, 0, nil, mcpEngineError(err)
	}

	db, err := kvDB(g.Connection, "")
	if err != nil {
		return nil, nil, 0, nil, err
	}

	if in.DB != nil {
		if db, err = kvDB(g.Connection, strconv.Itoa(*in.DB)); err != nil {
			return nil, nil, 0, nil, err
		}
	}

	return g, k, db, caller, nil
}

func (s *Server) registerKeyValueTools(server *mcp.Server, readOnly bool) {
	closed := false
	destructive := true

	ro := func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed}
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "kv_databases",
		Annotations: ro("List key-value databases"),
		Description: "List the numbered databases of a key-value connection (kind keyvalue in " + mcpToolPrefix + "list_connections) with their key counts.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kvIn) (*mcp.CallToolResult, kvDatabasesOut, error) {
		g, k, _, _, err := s.mcpKeyValue(ctx, req, in)
		if err != nil {
			return nil, kvDatabasesOut{}, err
		}

		ctx, cancel := s.externalContext(ctx, g.Connection)
		defer cancel()

		list, err := k.Databases(ctx)
		if err != nil {
			return nil, kvDatabasesOut{}, mcpEngineError(err)
		}

		return nil, kvDatabasesOut{Connection: g.Connection.Name, Databases: list}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "kv_scan",
		Annotations: ro("Scan keys"),
		Description: "List keys matching a glob pattern, with their types and times to live, a page at a time without blocking the server. " +
			"Pass next back as cursor for the following page.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kvScanIn) (*mcp.CallToolResult, kvScanOut, error) {
		g, k, db, caller, err := s.mcpKeyValue(ctx, req, in.kvIn)
		if err != nil {
			return nil, kvScanOut{}, err
		}

		res, err := s.scanKeys(ctx, caller.user, g, k, db, datastore.ScanKeys{Pattern: in.Pattern, Type: in.Type, Cursor: in.Cursor, Limit: in.Limit}, "mcp")
		if err != nil {
			return nil, kvScanOut{}, mcpEngineError(err)
		}

		return nil, kvScanOut{Connection: g.Connection.Name, DB: db, Keys: res.Keys, Next: res.Next}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "kv_get",
		Annotations: ro("Read a key"),
		Description: "Read a key's value by its type, with its time to live: a string, a hash's fields, a list's or set's members, a sorted set's " +
			"members with scores, or a stream's latest entries. Large values are cut at 1000 elements.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kvKeyIn) (*mcp.CallToolResult, kvGetOut, error) {
		g, k, db, caller, err := s.mcpKeyValue(ctx, req, in.kvIn)
		if err != nil {
			return nil, kvGetOut{}, err
		}

		v, err := s.getKey(ctx, caller.user, g, k, db, in.Key, "mcp")
		if err != nil {
			return nil, kvGetOut{}, mcpEngineError(err)
		}

		return nil, kvGetOut{Connection: g.Connection.Name, DB: db, Value: v}, nil
	})

	commandAnnotations := ro("Run a command")
	if !readOnly {
		commandAnnotations = &mcp.ToolAnnotations{Title: "Run a command", DestructiveHint: &destructive, OpenWorldHint: &closed}
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "kv_command",
		Annotations: commandAnnotations,
		Description: "Run one command, as redis-cli takes it. Commands that read always run; those that write need a token that may write and write " +
			"access for agents on the connection, and on production connections the user confirms first. Only commands on the keys of one " +
			"database run: those that administer the server, block, subscribe, change the session, reach another database or server (SELECT, " +
			"MULTI, CLIENT, MOVE, MIGRATE…) and scripts (EVAL, FCALL) are refused; pass db instead of SELECT.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kvCommandIn) (*mcp.CallToolResult, kvCommandOut, error) {
		g, k, db, caller, err := s.mcpKeyValue(ctx, req, in.kvIn)
		if err != nil {
			return nil, kvCommandOut{}, err
		}

		args, class, err := s.classifyCommand(ctx, g, k, in.Command)
		if err != nil {
			return nil, kvCommandOut{}, mcpEngineError(err)
		}

		if class == datastore.CommandWrite {
			if readOnly {
				return nil, kvCommandOut{}, errors.New("this command writes, and this token is read-only")
			}

			if err := s.mcpExternalWrite(ctx, req, caller, g, "keys", in.Command, false); err != nil {
				return nil, kvCommandOut{}, err
			}
		}

		reply, err := s.runCommand(ctx, caller.user, g, k, db, args, class, in.Command, "mcp")
		if err != nil {
			return nil, kvCommandOut{}, mcpEngineError(err)
		}

		return nil, kvCommandOut{Connection: g.Connection.Name, DB: db, Reply: reply}, nil
	})

	if readOnly {
		return
	}

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "kv_set",
		Annotations: &mcp.ToolAnnotations{Title: "Write a key", DestructiveHint: &destructive, OpenWorldHint: &closed},
		Description: "Write a key's whole value, replacing what it held. Needs write access for agents on the connection; on production " +
			"connections the user confirms first. Only write what the user asked for.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kvSetIn) (*mcp.CallToolResult, kvWriteOut, error) {
		g, k, db, caller, err := s.mcpKeyValue(ctx, req, in.kvIn)
		if err != nil {
			return nil, kvWriteOut{}, err
		}

		value, err := optionalJSON(in.Value)
		if err != nil {
			return nil, kvWriteOut{}, err
		}

		w := datastore.KVWrite{Key: in.Key, Type: in.Type, Value: value, TTL: in.TTL, New: in.New}
		if err := datastore.CheckWrite(&w); err != nil {
			return nil, kvWriteOut{}, err
		}

		if err := s.mcpExternalWrite(ctx, req, caller, g, "keys", describeCall("set", kvRef(db, in.Key), map[string]any{"type": in.Type}), false); err != nil {
			return nil, kvWriteOut{}, err
		}

		if err := s.setKey(ctx, caller.user, g, k, db, w, "mcp"); err != nil {
			return nil, kvWriteOut{}, mcpEngineError(err)
		}

		return nil, kvWriteOut{Connection: g.Connection.Name, DB: db, OK: true}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "kv_expire",
		Annotations: &mcp.ToolAnnotations{Title: "Set a key's expiry", OpenWorldHint: &closed},
		Description: "Set a key's time to live in seconds, or remove it with 0. Needs write access for agents on the connection; on production " +
			"connections the user confirms first.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kvExpireIn) (*mcp.CallToolResult, kvWriteOut, error) {
		g, k, db, caller, err := s.mcpKeyValue(ctx, req, in.kvIn)
		if err != nil {
			return nil, kvWriteOut{}, err
		}

		if err := s.mcpExternalWrite(ctx, req, caller, g, "keys", describeCall("expire", kvRef(db, in.Key), map[string]any{"ttl": in.TTL}), false); err != nil {
			return nil, kvWriteOut{}, err
		}

		ok, err := s.expireKey(ctx, caller.user, g, k, db, in.Key, in.TTL, "mcp")
		if err != nil {
			return nil, kvWriteOut{}, mcpEngineError(err)
		}

		return nil, kvWriteOut{Connection: g.Connection.Name, DB: db, OK: ok}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "kv_delete",
		Annotations: &mcp.ToolAnnotations{Title: "Delete keys", DestructiveHint: &destructive, OpenWorldHint: &closed},
		Description: "Delete keys. Needs write access for agents on the connection; on production connections the user confirms first. " +
			"Only delete what the user asked for.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kvDeleteIn) (*mcp.CallToolResult, kvWriteOut, error) {
		g, k, db, caller, err := s.mcpKeyValue(ctx, req, in.kvIn)
		if err != nil {
			return nil, kvWriteOut{}, err
		}

		if err := datastore.CheckKeys(in.Keys); err != nil {
			return nil, kvWriteOut{}, err
		}

		if err := s.mcpExternalWrite(ctx, req, caller, g, "keys", describeCall("delete", "db"+fmt.Sprint(db), map[string]any{"keys": in.Keys}), false); err != nil {
			return nil, kvWriteOut{}, err
		}

		n, err := s.deleteKeys(ctx, caller.user, g, k, db, in.Keys, "mcp")
		if err != nil {
			return nil, kvWriteOut{}, mcpEngineError(err)
		}

		return nil, kvWriteOut{Connection: g.Connection.Name, DB: db, OK: true, Deleted: n}, nil
	})
}
