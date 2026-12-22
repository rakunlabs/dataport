package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// An agent that cannot reach the download link's address, as in a sandbox
// that resolves only the MCP server, exports with delivery "mcp" instead.
// The export runs in the background into the store, in chunks, and the
// agent reads the file back through dataport_export_read over the same MCP
// connection, any replica answering. Files expire within the hour.

const (
	// mcpExportReadTTL is how long a file kept for reading stays.
	mcpExportReadTTL = time.Hour
	// mcpExportChunk is the size of one stored chunk.
	mcpExportChunk = 256 << 10
	// mcpExportReadMax is the most bytes one read returns, before base64;
	// a script calling through a client with a 256 KiB result limit asks
	// for less with length.
	mcpExportReadMax = 1 << 20
	// mcpExportReadDefault is what one read returns by default: its base64
	// with the JSON around it stays below 256 KiB.
	mcpExportReadDefault = 128 << 10
	// mcpExportReadCap bounds the file kept, whatever the row limit.
	mcpExportReadCap = 512 << 20
	// mcpExportHeartbeat is how often a running export says so.
	mcpExportHeartbeat = 15 * time.Second
)

type exportReadIn struct {
	ExportID string `json:"export_id" jsonschema:"export_id from dataport_export with delivery mcp"`
	Offset   int64  `json:"offset,omitempty" jsonschema:"byte offset to read from; next_offset of the last read"`
	Length   int    `json:"length,omitempty" jsonschema:"bytes to read, at most 1048576; default 131072. The data comes base64 encoded, a third larger"`
	// Gzip asks for the piece gzip-compressed before base64.
	Gzip bool `json:"gzip,omitempty" jsonschema:"compress the piece with gzip before base64; decompress each piece on its own"`
}

type exportReadOut struct {
	Instance string `json:"instance,omitempty"`
	ExportID string `json:"export_id"`
	Filename string `json:"filename"`
	Format   string `json:"format"`
	// Status is running while the export is still being written, done when
	// the file is whole.
	Status string `json:"status" jsonschema:"running (read again later; bytes so far is size), or done"`
	Size   int64  `json:"size" jsonschema:"bytes of the file written so far; the whole file once status is done"`
	Rows   int64  `json:"rows,omitempty"`
	// Truncated is set when the row limit ended the file early.
	Truncated  bool   `json:"truncated,omitempty"`
	Offset     int64  `json:"offset"`
	Length     int    `json:"length" jsonschema:"bytes in data, before encoding"`
	Encoding   string `json:"encoding" jsonschema:"base64, or gzip+base64"`
	Data       string `json:"data"`
	NextOffset int64  `json:"next_offset,omitempty" jsonschema:"offset of the next read; absent once everything was read"`
	EOF        bool   `json:"eof" jsonschema:"the whole file was read"`
}

func (s *Server) registerExportReadTool(server *mcp.Server) {
	closed := false

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "export_read",
		Annotations: &mcp.ToolAnnotations{Title: "Read an export", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed},
		Description: "Read a file made by " + mcpToolPrefix + "export with delivery mcp, a piece at a time, base64 encoded: start at offset 0 " +
			"and read from next_offset until eof. While status is running the file is still being written; read again shortly. " +
			"Files are kept for an hour and only for the user who exported them.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in exportReadIn) (*mcp.CallToolResult, exportReadOut, error) {
		return s.mcpExportRead(ctx, req, in)
	})
}

// startExportForRead runs an export into the store in the background.
func (s *Server) startExportForRead(ctx context.Context, caller *mcpCaller, g *store.Grant, password string, x mcpExportRequest) (*store.MCPExport, error) {
	e := &store.MCPExport{
		UserID: caller.user.ID, TokenID: caller.token.ID, ConnectionID: g.Connection.ID,
		Filename: x.Filename, Format: x.Format, ChunkSize: mcpExportChunk,
		ExpiresAt: time.Now().Add(mcpExportReadTTL).UnixMilli(),
	}

	if err := s.store.CreateMCPExport(ctx, e); err != nil {
		return nil, err
	}

	if !s.addWorker() {
		_ = s.store.DeleteMCPExport(context.WithoutCancel(ctx), e.ID)

		return nil, errors.New("the server is shutting down")
	}

	run, _ := s.mcpExportRun(caller, g, password, x)

	go func() {
		defer s.notebookWorkers.Done()

		work, cancel := context.WithTimeout(s.notebookContext, mcpExportReadTTL)
		defer cancel()

		go s.heartbeatExport(work, cancel, e.ID)

		s.writeExportForRead(work, run, e)
	}()

	return e, nil
}

// heartbeatExport marks an export as running until ctx is done, so readers
// can tell one cut off by a crash. It cancels an export that is gone.
func (s *Server) heartbeatExport(ctx context.Context, cancel context.CancelFunc, id string) {
	ticker := time.NewTicker(mcpExportHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ok, err := s.store.HeartbeatMCPExport(ctx, id)

			switch {
			case err != nil:
				// A store error may pass; the next beat tries again.
				if ctx.Err() == nil {
					slog.Warn("mcp export heartbeat", "export", id, "error", err)
				}
			case !ok:
				cancel()

				return
			}
		}
	}
}

// chunkWriter stores what is written in chunks.
type chunkWriter struct {
	ctx   context.Context
	s     *store.Store
	id    string
	buf   []byte
	seq   int
	total int64
}

var errExportTooLarge = fmt.Errorf("the export passed %d MiB; export fewer rows or use the download link", mcpExportReadCap>>20)

func (c *chunkWriter) Write(p []byte) (int, error) {
	if c.total+int64(len(p)) > mcpExportReadCap {
		return 0, errExportTooLarge
	}

	c.buf = append(c.buf, p...)
	c.total += int64(len(p))

	for len(c.buf) >= mcpExportChunk {
		if err := c.flush(mcpExportChunk); err != nil {
			return 0, err
		}
	}

	return len(p), nil
}

func (c *chunkWriter) flush(n int) error {
	if n == 0 {
		return nil
	}

	if err := c.s.AddMCPExportChunk(c.ctx, c.id, c.seq, base64.StdEncoding.EncodeToString(c.buf[:n])); err != nil {
		return err
	}

	c.seq++
	c.buf = append(c.buf[:0], c.buf[n:]...)

	return nil
}

func (s *Server) writeExportForRead(ctx context.Context, run exportRun, e *store.MCPExport) {
	if run.write == nil {
		run.write = func(ctx context.Context, w io.Writer) (*engine.ExportStats, error) {
			return s.engine.Export(ctx, run.grant.Connection, run.password, run.req, w)
		}
	}

	cw := &chunkWriter{ctx: ctx, s: s.store, id: e.ID}
	start := time.Now()

	stats, err := run.write(ctx, cw)
	if err == nil {
		err = cw.flush(len(cw.buf))
	}

	var rows int64
	if stats != nil {
		rows = stats.Rows
	}

	s.log(context.WithoutCancel(ctx), run.user, run.grant.Connection, run.what+"\n-- read back through MCP", err, rows, time.Since(start).Milliseconds(), run.source)

	done, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	if err != nil {
		slog.Warn("mcp export for read failed", "export", e.ID, "error", err)

		// The reader hears why, on any replica.
		if err := s.store.FailMCPExport(done, e.ID, mcpEngineError(err).Error()); err != nil {
			slog.Error("fail mcp export", "export", e.ID, "error", err)
		}

		return
	}

	if err := s.store.FinishMCPExport(done, e.ID, cw.total, rows, stats != nil && stats.Truncated); err != nil {
		slog.Error("finish mcp export", "export", e.ID, "error", err)
	}
}

func (s *Server) mcpExportRead(ctx context.Context, req *mcp.CallToolRequest, in exportReadIn) (*mcp.CallToolResult, exportReadOut, error) {
	caller, err := callerOf(req)
	if err != nil {
		return nil, exportReadOut{}, err
	}

	// Turned off, files already made are not handed out either.
	if !s.mcpCfg().ExportEnabled {
		return nil, exportReadOut{}, errors.New("an administrator turned exports for agents off")
	}

	switch {
	case in.Offset < 0 || in.Offset > mcpExportReadCap:
		return nil, exportReadOut{}, fmt.Errorf("offset must be between 0 and %d", mcpExportReadCap)
	case in.Length < 0 || in.Length > mcpExportReadMax:
		return nil, exportReadOut{}, fmt.Errorf("length must be between 1 and %d", mcpExportReadMax)
	case in.Length == 0:
		in.Length = mcpExportReadDefault
	}

	e, err := s.store.GetMCPExport(ctx, caller.user.ID, in.ExportID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, exportReadOut{}, fmt.Errorf("unknown or expired export %q on this dataport instance; export again", in.ExportID)
	}

	if err != nil {
		return nil, exportReadOut{}, err
	}

	// The grant may have been taken away since, or the token may be for
	// one other connection.
	if _, _, err := s.mcpGrantOf(ctx, caller, e.ConnectionID); err != nil {
		return nil, exportReadOut{}, mcpEngineError(err)
	}

	if e.Error != "" {
		return nil, exportReadOut{}, fmt.Errorf("the export failed: %s", e.Error)
	}

	if e.Interrupted() {
		return nil, exportReadOut{}, errors.New("the export was cut off before the file was whole, as when the server restarts; discard what was read and export again")
	}

	out := exportReadOut{
		Instance: instanceName(caller.base), ExportID: e.ID, Filename: e.Filename, Format: e.Format,
		Status: "running", Offset: in.Offset, Encoding: "base64",
	}

	if e.Complete {
		out.Status, out.Rows, out.Truncated = "done", e.Rows, e.Truncated
	}

	data, written, err := s.readExportRange(ctx, e, in.Offset, in.Length)
	if err != nil {
		return nil, exportReadOut{}, err
	}

	out.Size = written
	if e.Complete {
		out.Size = e.Bytes
	}

	out.Length = len(data)
	next := in.Offset + int64(len(data))

	switch {
	case e.Complete && next >= e.Bytes:
		out.EOF = true
	case len(data) > 0 || !e.Complete:
		out.NextOffset = next
	}

	if in.Gzip {
		var b bytes.Buffer

		zw := gzip.NewWriter(&b)
		_, _ = zw.Write(data)
		_ = zw.Close()
		data, out.Encoding = b.Bytes(), "gzip+base64"
	}

	out.Data = base64.StdEncoding.EncodeToString(data)

	return nil, out, nil
}

// readExportRange reads up to length bytes from offset out of the stored
// chunks, and reports how many bytes are stored so far.
func (s *Server) readExportRange(ctx context.Context, e *store.MCPExport, offset int64, length int) ([]byte, int64, error) {
	size := int64(e.ChunkSize)
	first := int(offset / size)
	count := int((offset+int64(length)-1)/size) - first + 1

	chunks, err := s.store.MCPExportChunks(ctx, e.ID, first, count)
	if err != nil {
		return nil, 0, err
	}

	var buf []byte

	for _, c := range chunks {
		b, err := base64.StdEncoding.DecodeString(c)
		if err != nil {
			return nil, 0, err
		}

		buf = append(buf, b...)
	}

	written := e.Bytes
	if !e.Complete {
		if written, err = s.exportWritten(ctx, e); err != nil {
			return nil, 0, err
		}
	}

	skip := int(offset - int64(first)*size)
	if skip >= len(buf) {
		return []byte{}, written, nil
	}

	buf = buf[skip:]
	if len(buf) > length {
		buf = buf[:length]
	}

	return buf, written, nil
}

// exportWritten is how many bytes of a running export are stored: every
// chunk before the last one is full.
func (s *Server) exportWritten(ctx context.Context, e *store.MCPExport) (int64, error) {
	seq, data, err := s.store.LastMCPExportChunk(ctx, e.ID)
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil
	}

	if err != nil {
		return 0, err
	}

	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return 0, err
	}

	return int64(seq)*int64(e.ChunkSize) + int64(len(b)), nil
}
