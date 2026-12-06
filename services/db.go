// Package services — db.go: client for the dataservice.
//
// This service holds NO database connection. Every query is sent to the
// dataservice's internal HTTP API and result values come back in
// PostgreSQL text format with their column OIDs, so decoding uses pgx's
// pgtype system and handlers keep the exact pgx scanning semantics
// (including pgx.ErrNoRows and tag.RowsAffected()).
package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// Pool is a client handle for the dataservice. It is safe for concurrent
// use and carries no connection state of its own.
type Pool struct {
	base  string
	token string
	hc    *http.Client
}

// Connect creates a dataservice client and verifies reachability.
func Connect(ctx context.Context, baseURL, token string) (*Pool, error) {
	p := &Pool{
		base:  strings.TrimRight(baseURL, "/"),
		token: token,
		hc:    &http.Client{Timeout: 60 * time.Second},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+"/healthz", nil)
	if err != nil {
		return nil, err
	}
	p.authorize(req)
	resp, err := p.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dataservice unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dataservice health check: status %d", resp.StatusCode)
	}
	return p, nil
}

// Close is a no-op; the client holds no persistent connections.
func (p *Pool) Close() {}

// ---- wire protocol -------------------------------------------------------

type queryRequest struct {
	SQL  string `json:"sql"`
	Args []any  `json:"args"`
	TxID string `json:"tx_id,omitempty"`
}

type columnInfo struct {
	Name string `json:"name"`
	OID  uint32 `json:"oid"`
}

type queryResponse struct {
	Columns []columnInfo `json:"columns"`
	Rows    [][]*string  `json:"rows"`
}

type apiError struct {
	Error string `json:"error"`
}

func (p *Pool) authorize(req *http.Request) {
	if p.token != "" {
		req.Header.Set("X-Internal-Token", p.token)
	}
}

// do POSTs body to the dataservice and decodes the JSON response into out.
func (p *Pool) do(ctx context.Context, path string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	p.authorize(req)

	resp, err := p.hc.Do(req)
	if err != nil {
		return fmt.Errorf("dataservice call %s: %w", path, err)
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var ae apiError
		if json.Unmarshal(payload, &ae) == nil && ae.Error != "" {
			return fmt.Errorf("dataservice: %s", ae.Error)
		}
		return fmt.Errorf("dataservice %s: status %d", path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(payload, out)
}

// ---- Rows / Row ----------------------------------------------------------

// Rows is the client-side equivalent of pgx.Rows.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Close()
	Err() error
	FieldDescriptions() []pgconn.FieldDescription
}

// Row is the client-side equivalent of pgx.Row.
type Row interface {
	Scan(dest ...any) error
}

type rowsImpl struct {
	cols []columnInfo
	data [][]*string
	idx  int
	err  error
	tm   *pgtype.Map
}

func (r *rowsImpl) Next() bool {
	r.idx++
	return r.err == nil && r.idx < len(r.data)
}

func (r *rowsImpl) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if r.idx < 0 || r.idx >= len(r.data) {
		return fmt.Errorf("Scan called without calling Next")
	}
	row := r.data[r.idx]
	if len(dest) != len(row) {
		return fmt.Errorf("got %d values but %d destinations", len(row), len(dest))
	}
	for i, d := range dest {
		var src []byte
		if row[i] != nil {
			src = []byte(*row[i])
		}
		if err := r.tm.Scan(r.cols[i].OID, pgx.TextFormatCode, src, d); err != nil {
			return fmt.Errorf("can't scan into dest[%d] (column %s): %w", i, r.cols[i].Name, err)
		}
	}
	return nil
}

func (r *rowsImpl) Close()     {}
func (r *rowsImpl) Err() error { return r.err }

func (r *rowsImpl) FieldDescriptions() []pgconn.FieldDescription {
	fds := make([]pgconn.FieldDescription, len(r.cols))
	for i, c := range r.cols {
		fds[i] = pgconn.FieldDescription{Name: c.Name, DataTypeOID: c.OID}
	}
	return fds
}

type rowImpl struct{ r *rowsImpl }

func (rw *rowImpl) Scan(dest ...any) error {
	if rw.r.err != nil {
		return rw.r.err
	}
	if len(rw.r.data) == 0 {
		return pgx.ErrNoRows
	}
	rw.r.idx = 0
	return rw.r.Scan(dest...)
}

// ---- Querier -------------------------------------------------------------

// Querier is satisfied by both *Pool and *Tx so handlers can run the same
// queries inside or outside a organization transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) Row
}

// Exec runs a statement via the dataservice (outside a transaction).
func (p *Pool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return p.execTx(ctx, "", sql, args)
}

// Query runs a query via the dataservice (outside a transaction).
func (p *Pool) Query(ctx context.Context, sql string, args ...any) (Rows, error) {
	return p.queryTx(ctx, "", sql, args)
}

// QueryRow runs a query expected to return at most one row.
func (p *Pool) QueryRow(ctx context.Context, sql string, args ...any) Row {
	rows, err := p.queryTx(ctx, "", sql, args)
	return &rowImpl{r: toImpl(rows, err)}
}

func (p *Pool) execTx(ctx context.Context, txID, sql string, args []any) (pgconn.CommandTag, error) {
	var resp struct {
		CommandTag string `json:"command_tag"`
	}
	if err := p.do(ctx, "/v1/exec", queryRequest{SQL: sql, Args: args, TxID: txID}, &resp); err != nil {
		return pgconn.CommandTag{}, err
	}
	return pgconn.NewCommandTag(resp.CommandTag), nil
}

func (p *Pool) queryTx(ctx context.Context, txID, sql string, args []any) (Rows, error) {
	var resp queryResponse
	if err := p.do(ctx, "/v1/query", queryRequest{SQL: sql, Args: args, TxID: txID}, &resp); err != nil {
		return nil, err
	}
	return &rowsImpl{cols: resp.Columns, data: resp.Rows, idx: -1, tm: pgtype.NewMap()}, nil
}

func toImpl(rows Rows, err error) *rowsImpl {
	if err != nil {
		return &rowsImpl{idx: -1, err: err}
	}
	return rows.(*rowsImpl)
}

// ---- organization transactions ---------------------------------------------------

// Tx is a handle for one open transaction on the dataservice.
type Tx struct {
	p  *Pool
	id string
}

// Exec runs a statement inside the transaction.
func (t *Tx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return t.p.execTx(ctx, t.id, sql, args)
}

// Query runs a query inside the transaction.
func (t *Tx) Query(ctx context.Context, sql string, args ...any) (Rows, error) {
	return t.p.queryTx(ctx, t.id, sql, args)
}

// QueryRow runs a single-row query inside the transaction.
func (t *Tx) QueryRow(ctx context.Context, sql string, args ...any) Row {
	rows, err := t.p.queryTx(ctx, t.id, sql, args)
	return &rowImpl{r: toImpl(rows, err)}
}

// OrgTx runs fn inside a dataservice transaction that carries the organization
// context for PostgreSQL row-level security (app.org_id / app.user_id
// GUCs are set server-side by the dataservice).
func (p *Pool) OrgTx(ctx context.Context, orgID, userID uuid.UUID, fn func(Querier) error) error {
	var begin struct {
		TxID string `json:"tx_id"`
	}
	if err := p.do(ctx, "/v1/tx/begin", map[string]string{
		"org_id":  orgID.String(),
		"user_id": userID.String(),
	}, &begin); err != nil {
		return err
	}

	tx := &Tx{p: p, id: begin.TxID}
	committed := false
	defer func() {
		if !committed {
			// Outlive the request context for cleanup.
			_ = p.do(context.Background(), "/v1/tx/rollback", map[string]string{"tx_id": tx.id}, nil)
		}
	}()

	if err := fn(tx); err != nil {
		return err
	}
	if err := p.do(ctx, "/v1/tx/commit", map[string]string{"tx_id": tx.id}, nil); err != nil {
		return err
	}
	committed = true
	return nil
}
