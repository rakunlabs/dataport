package datastore

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	RegisterVector(VectorType{Type: "pinecone", DefaultPort: 443, HostOptional: true, Check: checkSSL, Open: openPinecone})
}

// Pinecone is a cloud service: the control plane at api.pinecone.io lists
// the indexes and names the host of each, where its vectors are read and
// written. The password is the API key; the host is left empty, or names
// another control plane, such as Pinecone Local.
//
// An index is a collection, and each namespace of it besides the default
// one a collection of its own, written index/namespace. Filters are
// Pinecone's metadata filters, such as {"lang": {"$eq": "en"}}. Listing
// points needs a serverless index and takes no filter.

const pineconeVersion = "2025-04"

type pinecone struct {
	control *httpStore
	https   bool
}

func openPinecone(c *store.Connection, password string) (VectorStore, error) {
	cc := *c
	if strings.TrimSpace(cc.Host) == "" {
		cc.Host = "https://api.pinecone.io"
	}

	base, client, err := endpoint(&cc, 443)
	if err != nil {
		return nil, err
	}

	header := http.Header{}
	header.Set("X-Pinecone-Api-Version", pineconeVersion)

	if password != "" {
		header.Set("Api-Key", password)
	}

	h := &httpStore{name: "pinecone", base: base, client: client, header: header, userCreds: c.UserCredentials}

	return &pinecone{control: h, https: strings.HasPrefix(base, "https://")}, nil
}

func (p *pinecone) do(ctx context.Context, h *httpStore, method, path string, body, out any) error {
	status, data, err := h.sendJSON(ctx, method, path, body)
	if err != nil {
		return err
	}

	if status >= 300 {
		var e struct {
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
		}

		msg := http.StatusText(status)

		if decode(data, &e) == nil {
			if e.Error.Message != "" {
				msg = e.Error.Message
			} else if e.Message != "" {
				msg = e.Message
			}
		} else if s := strings.TrimSpace(string(data)); s != "" && len(s) < 500 {
			msg = s
		}

		if status >= 500 {
			return h.connErr("%s", msg)
		}

		return refused("%s", msg)
	}

	if out == nil || len(data) == 0 {
		return nil
	}

	if err := decode(data, out); err != nil {
		return h.connErr("the answer is not JSON; %w", err)
	}

	return nil
}

type pineconeIndex struct {
	Name      string `json:"name"`
	Dimension int    `json:"dimension"`
	Metric    string `json:"metric"`
	Host      string `json:"host"`
	Status    struct {
		Ready bool   `json:"ready"`
		State string `json:"state"`
	} `json:"status"`
	VectorType string `json:"vector_type"`
}

func (p *pinecone) indexes(ctx context.Context) ([]pineconeIndex, error) {
	var out struct {
		Indexes []pineconeIndex `json:"indexes"`
	}

	err := p.do(ctx, p.control, http.MethodGet, "/indexes", nil, &out)

	return out.Indexes, err
}

// target is an index and a namespace, from a collection name.
type pineconeTarget struct {
	index     pineconeIndex
	namespace string
	data      *httpStore
}

func (p *pinecone) dataPlane(ix pineconeIndex) *httpStore {
	host := ix.Host
	if !strings.Contains(host, "://") {
		if p.https {
			host = "https://" + host
		} else {
			host = "http://" + host
		}
	}

	d := *p.control
	d.base = strings.TrimRight(host, "/")

	return &d
}

func (p *pinecone) target(ctx context.Context, collection string) (*pineconeTarget, error) {
	name, ns, _ := strings.Cut(collection, "/")

	var ix pineconeIndex
	if err := p.do(ctx, p.control, http.MethodGet, "/indexes/"+url.PathEscape(name), nil, &ix); err != nil {
		return nil, err
	}

	if ix.Host == "" {
		return nil, refused("index %s has no host yet; it is %s", name, ix.Status.State)
	}

	return &pineconeTarget{index: ix, namespace: ns, data: p.dataPlane(ix)}, nil
}

type pineconeStats struct {
	Namespaces map[string]struct {
		VectorCount int64 `json:"vectorCount"`
	} `json:"namespaces"`
}

func (p *pinecone) stats(ctx context.Context, t *pineconeTarget) (*pineconeStats, error) {
	var s pineconeStats
	err := p.do(ctx, t.data, http.MethodPost, "/describe_index_stats", map[string]any{}, &s)

	return &s, err
}

func (p *pinecone) Collections(ctx context.Context) ([]Collection, error) {
	list, err := p.indexes(ctx)
	if err != nil {
		return nil, err
	}

	out := []Collection{}

	for _, ix := range list {
		out = append(out, Collection{Name: ix.Name})

		if !ix.Status.Ready || ix.Host == "" {
			continue
		}

		// Namespaces besides the default one show as collections of their own.
		s, err := p.stats(ctx, &pineconeTarget{index: ix, data: p.dataPlane(ix)})
		if err != nil {
			continue
		}

		for ns := range s.Namespaces {
			if ns != "" && ns != "__default__" {
				out = append(out, Collection{Name: ix.Name + "/" + ns})
			}
		}
	}

	sortBy(out, func(c Collection) string { return c.Name })

	return out, nil
}

func (p *pinecone) Collection(ctx context.Context, name string) (*Collection, error) {
	t, err := p.target(ctx, name)
	if err != nil {
		return nil, err
	}

	c := &Collection{Name: name, Status: strings.ToLower(t.index.Status.State), Payload: []PayloadField{},
		Vectors: []VectorParams{{Size: t.index.Dimension, Distance: t.index.Metric, Sparse: t.index.VectorType == "sparse"}}}

	if s, err := p.stats(ctx, t); err == nil {
		ns := t.namespace
		if _, ok := s.Namespaces[ns]; !ok && ns == "" {
			ns = "__default__"
		}

		n := s.Namespaces[ns].VectorCount
		c.Points = &n
	}

	return c, nil
}

type pineconeVector struct {
	ID       string         `json:"id"`
	Values   []float64      `json:"values,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
	Score    *float64       `json:"score,omitempty"`
}

func (v pineconeVector) point(withVectors bool) Point {
	p := Point{ID: v.ID, Payload: v.Metadata, Score: v.Score}
	if p.Payload == nil {
		p.Payload = map[string]any{}
	}

	if withVectors && v.Values != nil {
		p.Vector = v.Values
	}

	return p
}

func (p *pinecone) fetch(ctx context.Context, t *pineconeTarget, ids []string) (map[string]pineconeVector, error) {
	q := url.Values{"namespace": {t.namespace}}
	for _, id := range ids {
		q.Add("ids", id)
	}

	var out struct {
		Vectors map[string]pineconeVector `json:"vectors"`
	}

	err := p.do(ctx, t.data, http.MethodGet, "/vectors/fetch?"+q.Encode(), nil, &out)

	return out.Vectors, err
}

func (p *pinecone) Scroll(ctx context.Context, collection string, req ScrollRequest) (*ScrollResult, error) {
	if filterOf(req.Filter) != nil {
		return nil, refused("Pinecone lists points without a filter; use a similarity search to filter")
	}

	t, err := p.target(ctx, collection)
	if err != nil {
		return nil, err
	}

	q := url.Values{"namespace": {t.namespace}, "limit": {strconv.Itoa(min(req.Limit, 100))}}
	if token, ok := req.Offset.(string); ok && token != "" {
		q.Set("paginationToken", token)
	}

	var list struct {
		Vectors []struct {
			ID string `json:"id"`
		} `json:"vectors"`
		Pagination *struct {
			Next string `json:"next"`
		} `json:"pagination"`
	}

	if err := p.do(ctx, t.data, http.MethodGet, "/vectors/list?"+q.Encode(), nil, &list); err != nil {
		return nil, err
	}

	res := &ScrollResult{Points: []Point{}}

	if len(list.Vectors) > 0 {
		ids := make([]string, len(list.Vectors))
		for i, v := range list.Vectors {
			ids[i] = v.ID
		}

		vectors, err := p.fetch(ctx, t, ids)
		if err != nil {
			return nil, err
		}

		// fetch answers in no order; the listing's order is kept.
		for _, id := range ids {
			if v, ok := vectors[id]; ok {
				res.Points = append(res.Points, v.point(req.WithVectors))
			}
		}
	}

	if list.Pagination != nil && list.Pagination.Next != "" {
		res.Next = list.Pagination.Next
	}

	return res, nil
}

func (p *pinecone) Search(ctx context.Context, collection string, req SearchRequest) ([]Point, error) {
	f, err := objectFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	t, err := p.target(ctx, collection)
	if err != nil {
		return nil, err
	}

	body := map[string]any{"topK": req.Limit, "namespace": t.namespace, "includeMetadata": true, "includeValues": req.WithVectors}
	if f != nil {
		body["filter"] = f
	}

	if req.ID != nil {
		body["id"] = fmt.Sprint(req.ID)
	} else {
		body["vector"] = req.Vector
	}

	var out struct {
		Matches []pineconeVector `json:"matches"`
	}

	if err := p.do(ctx, t.data, http.MethodPost, "/query", body, &out); err != nil {
		return nil, err
	}

	points := []Point{}

	for _, m := range out.Matches {
		if req.ScoreThreshold != nil && m.Score != nil && *m.Score < *req.ScoreThreshold {
			continue
		}

		points = append(points, m.point(req.WithVectors))
	}

	return points, nil
}

func (p *pinecone) Count(ctx context.Context, collection string, filter json.RawMessage) (int64, error) {
	if filterOf(filter) != nil {
		return 0, refused("Pinecone counts a whole namespace only, without a filter")
	}

	c, err := p.Collection(ctx, collection)
	if err != nil || c.Points == nil {
		return 0, err
	}

	return *c.Points, nil
}

func (p *pinecone) Upsert(ctx context.Context, collection string, points []Point) error {
	t, err := p.target(ctx, collection)
	if err != nil {
		return err
	}

	vectors := make([]map[string]any, len(points))

	for i, pt := range points {
		v := map[string]any{"id": fmt.Sprint(pt.ID), "values": pt.Vector}
		if len(pt.Payload) > 0 {
			v["metadata"] = pt.Payload
		}

		vectors[i] = v
	}

	return p.do(ctx, t.data, http.MethodPost, "/vectors/upsert", map[string]any{"vectors": vectors, "namespace": t.namespace}, nil)
}

func (p *pinecone) Delete(ctx context.Context, collection string, ids []any, filter json.RawMessage) error {
	t, err := p.target(ctx, collection)
	if err != nil {
		return err
	}

	body := map[string]any{"namespace": t.namespace}

	if len(ids) > 0 {
		list := make([]string, len(ids))
		for i, id := range ids {
			list[i] = fmt.Sprint(id)
		}

		body["ids"] = list
	} else {
		f, err := objectFilter(filter)
		if err != nil {
			return err
		}

		body["filter"] = f
	}

	return p.do(ctx, t.data, http.MethodPost, "/vectors/delete", body, nil)
}
