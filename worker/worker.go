package worker

import (
	"context"
	"database/sql"
	"database_workload/config"
	"database_workload/generator"
	"database_workload/stats"

	"fmt"
	"log"
	"math/rand"
	"strings"
	"time"

	"github.com/dulao5/tidb-binary-multistmt"
	"github.com/dulao5/tidb-multistmt"
	_ "github.com/go-sql-driver/mysql"
)

// Worker executes workloads.
type Worker struct {
	id              int
	dbConnStr       string
	templates       []config.Template
	generators      [][]generator.Generator
	useTX           bool
	usePrepared     bool
	multiStatements bool
	// multiStatementsRaw selects multi-statement mode's "raw" rendering
	// (literal args inlined into SQL text, no PREPARE/EXECUTE at all)
	// instead of the default PreparedCache-backed one. See
	// config.Config.MultiStatementsMode.
	multiStatementsRaw bool
	// fixPreparedStatementReuse selects the non-multi path's fixed
	// prepared-statement reuse (BEGIN/COMMIT as plain text, no *sql.Tx
	// wrapping a cached *sql.Stmt) instead of the default (buggy, see
	// config.Config.FixPreparedStatementReuse's doc comment) tx.StmtContext
	// path.
	fixPreparedStatementReuse bool
	// pipelinedBinary selects the raw-protocol pipelined-EXECUTE path
	// instead of any of the above. See config.Config.PipelinedBinary and
	// pipelined_binary.go's package doc comment.
	pipelinedBinary bool
	isShortConn     bool
	rate            int
	db              *sql.DB

	// preparedCache gives multi-statement mode the same per-connection
	// PREPARE reuse stmtCache gives the binary-protocol path, but keyed by
	// the underlying physical connection (via tidb-multistmt's
	// PreparedCache) rather than by this Worker object — needed because
	// connection_type "short" hands out a fresh *sql.Conn from the pool
	// every session, and a prepared statement is only valid on the
	// specific physical connection it was PREPAREd on.
	preparedCache *multistmt.PreparedCache

	// longConn is the one persistent *sql.Conn reused across every
	// session/transaction when connection_type isn't "short". Prepared
	// statements are only valid for the specific *sql.Conn they were
	// prepared on, so this worker must keep reusing the same Conn object
	// (not just the same pooled DB) for stmtCache to actually save any
	// COM_STMT_PREPARE round trips across transactions.
	longConn *sql.Conn

	// connVars holds "connection"-scoped session variables: generated once
	// (the first time their defining param runs) and reused for as long as
	// this worker's connection lives, e.g. picking one random table per
	// connection the way sysbench's oltp-read-write does. With
	// connection_type "short" that is one session (see
	// resetConnectionScopedState).
	connVars map[string]interface{}

	// stmtCache holds prepared statements keyed by their fully-rendered SQL
	// text (after literal substitutions and array expansion), so a
	// template is only ever prepared once per underlying connection and
	// reused (via tx.StmtContext) for as long as that connection lives.
	stmtCache map[string]*sql.Stmt

	// rawDB/rawConn back the pipelinedBinary path only; see
	// pipelined_binary.go. rawDB is capped at maxConns=1 (see New) — this
	// worker only ever owns one physical connection via it at a time.
	rawDB   *binarymultistmt.DB
	rawConn *binarymultistmt.Conn
}

// New creates a new Worker.
func New(id int, cfg *config.Config) (*Worker, error) {
	gens := make([][]generator.Generator, len(cfg.Templates))
	for i, tmpl := range cfg.Templates {
		gens[i] = make([]generator.Generator, len(tmpl.Params))
		for j, param := range tmpl.Params {
			if param.Type == "ref" {
				// A "ref" param doesn't generate anything itself; it looks
				// up a value saved by an earlier param at runtime.
				continue
			}
			// Make a copy of the param to avoid issues with pointers
			p := param
			g, err := generator.New(&p)
			if err != nil {
				return nil, err
			}
			gens[i][j] = g
		}
	}

	var db *sql.DB
	var err error

	dbConnStr := cfg.DBConnStr
	if cfg.MultiStatements {
		// Required client capability flag for the driver to send a
		// semicolon-separated batch as a single request instead of
		// rejecting or splitting it.
		if strings.Contains(dbConnStr, "?") {
			dbConnStr += "&multiStatements=true"
		} else {
			dbConnStr += "?multiStatements=true"
		}
	}

	if cfg.ConnectionType == "short" {
		// Short-lived connections: force tcp-reuse and no idle connections.
		dsn := strings.Replace(dbConnStr, "tcp(", "tcp-reuse(", 1)
		db, err = sql.Open("mysql", dsn)
		if err != nil {
			log.Printf("Worker %d: ERROR failed to open DB connection: %v", id, err)
			return nil, err
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(0)
	} else {
		// Default to long-lived connections with a pool of 1.
		db, err = sql.Open("mysql", dbConnStr)
		if err != nil {
			log.Printf("Worker %d: ERROR failed to open DB connection: %v", id, err)
			return nil, err
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		db.SetConnMaxLifetime(5 * time.Minute)
	}

	if cfg.MultiStatements && (!cfg.UseTransaction || !cfg.UsePreparedStatements) {
		return nil, fmt.Errorf("multi_statements requires use_transaction and use_prepared_statements to both be true")
	}
	if cfg.FixPreparedStatementReuse && (cfg.MultiStatements || !cfg.UseTransaction || !cfg.UsePreparedStatements) {
		return nil, fmt.Errorf("fix_prepared_statement_reuse requires use_transaction and use_prepared_statements to both be true, and multi_statements to be false")
	}

	multiStatementsRaw := false
	switch cfg.MultiStatementsMode {
	case "", "prepared_cache":
		// default
	case "raw":
		multiStatementsRaw = true
	default:
		return nil, fmt.Errorf("multi_statements_mode must be %q or %q, got %q", "prepared_cache", "raw", cfg.MultiStatementsMode)
	}

	w := &Worker{
		id:                        id,
		dbConnStr:                 cfg.DBConnStr,
		templates:                 cfg.Templates,
		generators:                gens,
		useTX:                     cfg.UseTransaction,
		usePrepared:               cfg.UsePreparedStatements,
		multiStatements:           cfg.MultiStatements,
		multiStatementsRaw:        multiStatementsRaw,
		fixPreparedStatementReuse: cfg.FixPreparedStatementReuse,
		pipelinedBinary:           cfg.PipelinedBinary,
		isShortConn:               cfg.ConnectionType == "short",
		rate:                      cfg.RatePerThread,
		db:                        db,
		connVars:                  make(map[string]interface{}),
		stmtCache:                 make(map[string]*sql.Stmt),
		preparedCache:             multistmt.NewPreparedCache(0, 0),
	}
	if cfg.PipelinedBinary {
		// maxConns=1: this worker only ever drives one physical connection
		// through w.rawDB, reused across sessions for as long as the
		// worker lives — see acquireRawConn in pipelined_binary.go.
		rawDB, err := binarymultistmt.Open(cfg.DBConnStr, 1)
		if err != nil {
			log.Printf("Worker %d: ERROR failed to open pipelined-binary connection pool: %v", id, err)
			return nil, err
		}
		w.rawDB = rawDB
	}
	return w, nil
}

// getOrPrepareStmt returns a cached prepared statement for the given SQL
// text, preparing it (once, on the given conn) on first use. Callers must
// pass the exact *sql.Conn the statement will be run against: a prepared
// statement is only valid on the connection it was prepared on.
func (w *Worker) getOrPrepareStmt(ctx context.Context, conn *sql.Conn, sqlText string) (*sql.Stmt, error) {
	if stmt, ok := w.stmtCache[sqlText]; ok {
		return stmt, nil
	}
	stmt, err := conn.PrepareContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	w.stmtCache[sqlText] = stmt
	return stmt, nil
}

// splitLiteralAndBindArgs rewrites sqlText's "?" placeholders: params marked
// Literal are substituted directly into the SQL text (needed for
// identifier-position values like a table name suffix, which MySQL cannot
// bind as a query parameter), while the rest stay as "?" and are returned as
// bind args in order.
func splitLiteralAndBindArgs(sqlText string, params []config.Param, args []interface{}) (string, []interface{}) {
	sqlParts := strings.Split(sqlText, "?")
	if len(sqlParts)-1 != len(args) {
		return sqlText, args
	}

	var b strings.Builder
	bindArgs := make([]interface{}, 0, len(args))
	for i, arg := range args {
		b.WriteString(sqlParts[i])
		if params[i].IsLiteral() {
			b.WriteString(fmt.Sprintf("%v", arg))
		} else {
			b.WriteString("?")
			bindArgs = append(bindArgs, arg)
		}
	}
	b.WriteString(sqlParts[len(sqlParts)-1])
	return b.String(), bindArgs
}

// resolveArg produces the value to bind for a single param: either a fresh
// (or reused, for "ref") value looked up from session variables, or a
// freshly generated one — saving it into the right scope's variable store
// if the param has SaveAs set.
func (w *Worker) resolveArg(p *config.Param, gen generator.Generator, txVars map[string]interface{}) (interface{}, error) {
	var val interface{}

	if p.Type == "ref" {
		name := ""
		if p.RefName != nil {
			name = *p.RefName
		}
		v, ok := txVars[name]
		if !ok {
			v, ok = w.connVars[name]
		}
		if !ok {
			return nil, fmt.Errorf("session variable %q referenced before it was saved", name)
		}
		val = v
	} else {
		val = gen.Generate()

		if p.SaveAs != nil {
			name := *p.SaveAs
			if p.ScopeOrDefault() == "connection" {
				if existing, ok := w.connVars[name]; ok {
					// Already generated earlier in this worker's lifetime;
					// reuse it instead of the value just generated above.
					val = existing
				} else {
					w.connVars[name] = val
				}
			} else {
				txVars[name] = val
			}
		}
	}

	if p.Offset != nil {
		n, ok := val.(int64)
		if !ok {
			return nil, fmt.Errorf("offset is only supported for int64 values, got %T", val)
		}
		val = n + *p.Offset
	}

	return val, nil
}

// Run starts the worker's loop. It stops when the context is cancelled.
func (w *Worker) Run(ctx context.Context) {
	wait := time.Millisecond * time.Duration(100*rand.Float64())
	if w.rate > 0 {
		wait = time.Second / time.Duration(w.rate)
		wait = time.Duration(float64(wait) * (rand.Float64()))
	}
	time.Sleep(wait)
	var rateLimiter *time.Ticker
	rateExplain := "no limit"
	if w.rate > 0 {
		rateLimiter = time.NewTicker(time.Second / time.Duration(w.rate))
		defer rateLimiter.Stop()
		rateExplain = fmt.Sprintf("%d TPS", w.rate)
	}

	log.Printf("Worker %d started, rate: %s", w.id, rateExplain)
	for {
		select {
		case <-ctx.Done():
			log.Printf("Worker %d stopping", w.id)
			return
		default:
			t0 := time.Now()
			w.runSession(ctx)
			if ctx.Err() == nil { // skip the session cut short by shutdown
				stats.Record(time.Since(t0))
			}
			if rateLimiter != nil {
				<-rateLimiter.C
			}
		}
	}
}

func (w *Worker) runSession(ctx context.Context) {
	if w.pipelinedBinary {
		w.runSessionPipelinedBinary(ctx)
		return
	}
	if w.isShortConn {
		// Every session below gets a brand-new physical connection.
		w.resetConnectionScopedState()
	}
	if w.multiStatements {
		if w.multiStatementsRaw {
			w.runSessionMultiStatementRaw(ctx)
		} else {
			w.runSessionMultiStatement(ctx)
		}
		return
	}
	if w.fixPreparedStatementReuse {
		w.runSessionFixedPrepared(ctx)
		return
	}

	conn, ownConn, err := w.acquireConn(ctx)
	if err != nil {
		log.Printf("Worker %d: ERROR failed to get DB connection: %v", w.id, err)
		return
	}
	if ownConn {
		defer conn.Close()
	}

	// If anything below fails, drop cached state tied to this connection:
	// a broken connection also invalidates any prepared statements and
	// (if this session owns a long-lived conn) the conn itself, so the
	// next session starts clean instead of reusing something stale.
	sessionFailed := false
	defer func() {
		if sessionFailed && !w.isShortConn {
			w.dropLongConn()
			w.stmtCache = make(map[string]*sql.Stmt)
		}
	}()

	var tx *sql.Tx
	if w.useTX {
		tx, err = conn.BeginTx(ctx, nil)
		if err != nil {
			log.Printf("Worker %d: ERROR failed to begin transaction: %v", w.id, err)
			sessionFailed = true
			return
		}
	}

	// txVars holds "transaction"-scoped session variables: fresh for every
	// session/transaction, so e.g. a random id picked by the first
	// statement can be reused by later update/delete statements in the
	// same transaction.
	txVars := make(map[string]interface{})

	for i, tmpl := range w.templates {
		repeatTimes := tmpl.GetRepeat()
		for r := 0; r < repeatTimes; r++ {

			args := make([]interface{}, len(tmpl.Params))
			for j := range tmpl.Params {
				v, rerr := w.resolveArg(&tmpl.Params[j], w.generators[i][j], txVars)
				if rerr != nil {
					log.Printf("Worker %d: ERROR %v", w.id, rerr)
					if w.useTX {
						_ = tx.Rollback()
					}
					sessionFailed = true
					return
				}
				args[j] = v
			}

			if strings.TrimSpace(tmpl.SQL) == "" {
				// Local-only template: it exists purely to generate/save
				// session variables, there's nothing to send to the DB.
				continue
			}

			literalSQL, bindArgs := splitLiteralAndBindArgs(tmpl.SQL, tmpl.Params, args)
			finalSQL, finalArgs, eerr := multistmt.ExpandIn(literalSQL, bindArgs)
			if eerr != nil {
				log.Printf("Worker %d: ERROR %v", w.id, eerr)
				if w.useTX {
					_ = tx.Rollback()
				}
				sessionFailed = true
				return
			}

			isSelect := strings.HasPrefix(strings.TrimSpace(strings.ToUpper(finalSQL)), "SELECT")

			if w.usePrepared {
				var stmt *sql.Stmt
				stmt, err = w.getOrPrepareStmt(ctx, conn, finalSQL)
				if err == nil {
					runStmt := stmt
					if w.useTX {
						runStmt = tx.StmtContext(ctx, stmt)
					}
					if isSelect {
						var rows *sql.Rows
						rows, err = runStmt.QueryContext(ctx, finalArgs...)
						if err == nil {
							for rows.Next() {
							}
							err = rows.Err()
							rows.Close()
						}
					} else {
						_, err = runStmt.ExecContext(ctx, finalArgs...)
					}
				}
			} else if isSelect {
				var rows *sql.Rows
				if w.useTX {
					rows, err = tx.QueryContext(ctx, finalSQL, finalArgs...)
				} else {
					rows, err = conn.QueryContext(ctx, finalSQL, finalArgs...)
				}

				if err == nil {
					// read all result data to fix "connection reset by peer" error
					for rows.Next() {
					}
					err = rows.Err()
					rows.Close()
				}
			} else {
				if w.useTX {
					_, err = tx.ExecContext(ctx, finalSQL, finalArgs...)
				} else {
					_, err = conn.ExecContext(ctx, finalSQL, finalArgs...)
				}
			}
			if err != nil {
				log.Printf("Worker %d: ERROR failed to execute query or iterate rows: %v", w.id, err)
				if w.useTX {
					_ = tx.Rollback()
				}
				sessionFailed = true
				return
			}
		}
	}

	if w.useTX {
		if err := tx.Commit(); err != nil {
			log.Printf("Worker %d: ERROR failed to commit transaction: %v", w.id, err)
			sessionFailed = true
		}
	}
}

// resetConnectionScopedState drops every piece of client-side state that
// belongs to one physical connection, so a connection_type "short" session
// behaves like a real disconnect + connect (e.g. a PHP request): nothing
// prepared on, or decided for, the previous connection carries over.
//
//   - stmtCache: its *sql.Stmt values are bound to the *sql.Conn they were
//     prepared on. That conn was closed at the end of the previous session,
//     so reusing them fails with "sql: connection is already closed"
//     (the fix_prepared_statement_reuse path and the no-transaction
//     use_prepared_statements path call them directly). The server already
//     dropped them on disconnect, so they're simply forgotten, not closed.
//   - connVars: "connection"-scoped session variables (e.g. sysbench's
//     one-table-per-connection pick) are re-generated for the new
//     connection.
//   - preparedCache: multi_statements' per-connection PREPARE bookkeeping.
//     It is keyed by physical connection and so already correct, but every
//     closed connection would otherwise linger in it (up to its LRU cap).
func (w *Worker) resetConnectionScopedState() {
	w.stmtCache = make(map[string]*sql.Stmt)
	w.connVars = make(map[string]interface{})
	w.preparedCache = multistmt.NewPreparedCache(0, 0)
}

// acquireConn returns the *sql.Conn to use for this session, and whether
// this call is responsible for closing it once the session is done.
//
// For connection_type "short" it always opens (and later closes) a fresh
// connection, matching that mode's purpose. Otherwise it lazily acquires
// one persistent *sql.Conn and keeps reusing it across every session, since
// prepared statements are only valid on the specific *sql.Conn they were
// prepared on.
func (w *Worker) acquireConn(ctx context.Context) (*sql.Conn, bool, error) {
	if w.isShortConn {
		conn, err := w.db.Conn(ctx)
		return conn, true, err
	}
	if w.longConn == nil {
		conn, err := w.db.Conn(ctx)
		if err != nil {
			return nil, false, err
		}
		w.longConn = conn
	}
	return w.longConn, false, nil
}

// dropLongConn discards w.longConn after a session on it failed, so the
// next acquireConn call opens a fresh one instead of reusing something
// stale. It also closes the old *sql.Conn — not just forgetting Worker's
// own reference to it — because db.SetMaxOpenConns(1) means the pool won't
// hand out a replacement connection until this one is actually released;
// skipping Close here would make the very next acquireConn call (or
// w.db.Conn(ctx) in general) block forever waiting for a connection slot
// that will never free up on its own.
func (w *Worker) dropLongConn() {
	if w.longConn != nil {
		w.longConn.Close()
		w.longConn = nil
	}
}
