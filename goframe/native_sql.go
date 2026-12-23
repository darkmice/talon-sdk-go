package goframe

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	talon "github.com/darkmice/talon-sdk-go"
)

type nativeConnector struct{ path string }

func (c nativeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	db, err := talon.Open(c.path)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		db.Close()
		return nil, err
	}
	return &nativeConn{db: db}, nil
}
func (c nativeConnector) Driver() driver.Driver { return nativeDriver{} }

type nativeDriver struct{}

func (nativeDriver) Open(path string) (driver.Conn, error) {
	db, err := talon.Open(path)
	if err != nil {
		return nil, err
	}
	return &nativeConn{db: db}, nil
}

type nativeQueryDB interface {
	QueryResultContext(context.Context, string, ...talon.Value) (talon.SQLResult, error)
	ExecContext(context.Context, string, ...talon.Value) error
	SQLRollbackContext(context.Context) error
	RequireCapability(string) error
	Close()
}

type nativeConn struct {
	db      nativeQueryDB
	invalid atomic.Bool
}

func (c *nativeConn) Close() error { c.invalid.Store(true); c.db.Close(); return nil }

// Invalid terminal sessions are discarded by database/sql without ErrBadConn,
// which could cause automatic replay of a mutation whose outcome is unknown.
func (c *nativeConn) IsValid() bool { return !c.invalid.Load() }
func (c *nativeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *nativeConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.ReadOnly || opts.Isolation != driver.IsolationLevel(0) {
		return nil, errors.New("talon: requested transaction options are unsupported")
	}
	if err := c.db.RequireCapability("native_sql_session"); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTransactionsUnavailable, err)
	}
	if err := c.db.ExecContext(ctx, "BEGIN"); err != nil {
		_ = c.Close()
		return nil, err
	}
	return &nativeTx{db: c.db, conn: c, ctx: ctx}, nil
}

type nativeTx struct {
	db   nativeQueryDB
	conn *nativeConn
	ctx  context.Context
}

func (t *nativeTx) Commit() error {
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	err := mutationOutcomeError("COMMIT", t.db.ExecContext(ctx, "COMMIT"))
	if err != nil && t.conn != nil {
		_ = t.conn.Close()
	}
	return err
}
func (t *nativeTx) Rollback() error {
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	err := t.db.SQLRollbackContext(ctx)
	if err != nil && t.conn != nil {
		_ = t.conn.Close()
	}
	return err
}

// A malformed response after dispatch cannot prove the write outcome. Preserve
// the protocol cause and native codes, but expose uncertainty to retry callers.
// Core rejections (including busy at BEGIN) keep their original classification.
func mutationOutcomeError(operation string, err error) error {
	if talon.ErrorCodeOf(err) == talon.CodeProtocolViolation {
		return &talon.TalonError{Code: talon.CodeResultIndeterminate, NativeCode: talon.NativeCodeOf(err),
			Operation: operation, Message: "native SQL response could not prove the mutation outcome", Cause: err}
	}
	return err
}

func invalidMutationResult(operation, message string) error {
	return mutationOutcomeError(operation, &talon.TalonError{
		Code: talon.CodeProtocolViolation, Operation: operation, Message: message,
	})
}
func (c *nativeConn) Prepare(query string) (driver.Stmt, error) {
	return &nativeStmt{conn: c, query: query}, nil
}
func (c *nativeConn) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := c.db.QueryResultContext(ctx, "SHOW TABLES")
	return err
}
func (c *nativeConn) CheckNamedValue(value *driver.NamedValue) error {
	if value.Name != "" {
		return errors.New("talon: named SQL parameters are unsupported")
	}
	return nil // convertParam validates the closed Talon Value set before dispatch.
}

func (c *nativeConn) QueryContext(ctx context.Context, statement string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkUnsupportedLockClauses(statement); err != nil {
		return nil, err
	}
	params, err := convertParams(args)
	if err != nil {
		return nil, err
	}
	resultSet, err := c.db.QueryResultContext(ctx, statement, params...)
	if err != nil {
		return nil, err
	}
	result := &nativeRows{columns: resultSet.Columns, values: resultSet.Rows}
	for _, row := range resultSet.Rows {
		if len(row) != len(resultSet.Columns) {
			return nil, fmt.Errorf("talon: native row width %d does not match %d columns", len(row), len(resultSet.Columns))
		}
	}
	return result, nil
}

func (c *nativeConn) ExecContext(ctx context.Context, statement string, args []driver.NamedValue) (driver.Result, error) {
	tokens := scanSQLTokens(statement)
	if len(tokens) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("talon: empty SQL")
	}
	if op, savepointSQL, ok := normalizeSavepointSQL(tokens); ok {
		if len(args) != 0 {
			return nil, errors.New("talon: savepoint statements do not accept parameters")
		}
		if err := c.db.RequireCapability("native_sql_session"); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrTransactionsUnavailable, err)
		}
		execCtx := ctx
		// ROLLBACK TO SAVEPOINT is transaction cleanup: dispatch even when the
		// caller's context was cancelled so nested transactions unwind cleanly.
		if op == "ROLLBACK TO SAVEPOINT" && ctx.Err() != nil {
			execCtx = context.Background()
		} else if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := c.db.ExecContext(execCtx, savepointSQL); err != nil {
			mapped := mutationOutcomeError(op, err)
			if talon.ErrorCodeOf(mapped) == talon.CodeResultIndeterminate {
				_ = c.Close()
			}
			return nil, mapped
		}
		return nativeResult{}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	firstVerb := ""
	if tokens[0].kind == sqlTokenWord {
		firstVerb = tokens[0].upper
	}
	switch firstVerb {
	case "SELECT", "SHOW", "DESCRIBE", "EXPLAIN", "WITH", "BEGIN", "COMMIT", "ROLLBACK":
		return nil, errors.New("talon: query or transaction SQL cannot be sent through Exec")
	}
	if hasKeywordToken(tokens, "RETURNING") {
		return nil, errors.New("talon: use Query for SQL with RETURNING")
	}
	params, err := convertParams(args)
	if err != nil {
		return nil, err
	}
	mutationSQL := normalizeMutationSQL(statement)
	if mutation, ok := mutationKind(mutationSQL); ok {
		resultSet, err := c.db.QueryResultContext(ctx, mutationSQL, params...)
		if err != nil {
			mapped := mutationOutcomeError(mutation, err)
			if talon.ErrorCodeOf(mapped) == talon.CodeResultIndeterminate {
				_ = c.Close()
			}
			return nil, mapped
		}
		if resultSet.AffectedRows == nil {
			_ = c.Close()
			return nil, invalidMutationResult(mutation, "Core omitted affected rows")
		}
		if *resultSet.AffectedRows > math.MaxInt64 {
			_ = c.Close()
			return nil, invalidMutationResult(mutation, "affected row count exceeds database/sql range")
		}
		result := nativeResult{affected: int64(*resultSet.AffectedRows)}
		if resultSet.LastInsertID != nil {
			result.lastInsertID = *resultSet.LastInsertID
			result.hasInsertID = true
		}
		return result, nil
	}
	if firstVerb != "CREATE" && firstVerb != "ALTER" && firstVerb != "DROP" && firstVerb != "TRUNCATE" {
		return nil, errors.New("talon: unsupported Exec statement shape")
	}
	if hasExtraStatementSemicolon(tokens) {
		return nil, errors.New("talon: Exec accepts one statement at a time")
	}
	if _, err := c.db.QueryResultContext(ctx, statement, params...); err != nil {
		mapped := mutationOutcomeError(firstVerb, err)
		if talon.ErrorCodeOf(mapped) == talon.CodeResultIndeterminate {
			_ = c.Close()
		}
		return nil, mapped
	}
	return nativeResult{}, nil
}

func normalizeMutationSQL(statement string) string {
	trimmed := strings.TrimSpace(statement)
	upper := strings.ToUpper(trimmed)
	if strings.HasPrefix(upper, "INSERT IGNORE INTO ") {
		return "INSERT OR IGNORE INTO " + trimmed[len("INSERT IGNORE INTO "):]
	}
	if strings.HasPrefix(upper, "REPLACE INTO ") {
		return "INSERT OR REPLACE INTO " + trimmed[len("REPLACE INTO "):]
	}
	return trimmed
}

// mutationKind rejects multi-statement and result-bearing Exec calls before
// dispatch. Talon Core parses the accepted statement and owns write effects.
func mutationKind(statement string) (string, bool) {
	tokens := scanSQLTokens(statement)
	if hasExtraStatementSemicolon(tokens) || hasKeywordToken(tokens, "RETURNING") {
		return "", false
	}
	t := stripTrailingSemicolonTokens(tokens)
	if len(t) < 3 || t[0].kind != sqlTokenWord {
		return "", false
	}
	switch t[0].upper {
	case "INSERT":
		if hasKeywordSequence(t, "ON", "DUPLICATE") {
			return "", false
		}
		return "INSERT", true
	case "UPDATE":
		return "UPDATE", true
	case "DELETE":
		return "DELETE", true
	default:
		return "", false
	}
}

type nativeResult struct {
	affected     int64
	lastInsertID int64
	hasInsertID  bool
}

func (r nativeResult) RowsAffected() (int64, error) { return r.affected, nil }
func (r nativeResult) LastInsertId() (int64, error) {
	if !r.hasInsertID {
		return 0, ErrResultMetadataUnavailable
	}
	return r.lastInsertID, nil
}

type nativeStmt struct {
	conn  *nativeConn
	query string
}

func (*nativeStmt) Close() error  { return nil }
func (*nativeStmt) NumInput() int { return -1 }
func (s *nativeStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), positionalArgs(args))
}
func (s *nativeStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), positionalArgs(args))
}
func (s *nativeStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.conn.ExecContext(ctx, s.query, args)
}
func (s *nativeStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.conn.QueryContext(ctx, s.query, args)
}
func positionalArgs(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, value := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: value}
	}
	return out
}

func convertParams(args []driver.NamedValue) ([]talon.Value, error) {
	params := make([]talon.Value, len(args))
	for i, arg := range args {
		if arg.Name != "" {
			return nil, errors.New("talon: named SQL parameters are unsupported")
		}
		value, err := convertParam(arg.Value)
		if err != nil {
			return nil, fmt.Errorf("talon: parameter %d: %w", i+1, err)
		}
		params[i] = value
	}
	return params, nil
}
func convertParam(input interface{}) (talon.Value, error) {
	switch value := input.(type) {
	case talon.Value:
		return value, nil
	case nil:
		return talon.NullValue(), nil
	case int64:
		return talon.IntegerValue(value), nil
	case int:
		return talon.IntegerValue(int64(value)), nil
	case int32:
		return talon.IntegerValue(int64(value)), nil
	case int16:
		return talon.IntegerValue(int64(value)), nil
	case int8:
		return talon.IntegerValue(int64(value)), nil
	case uint64:
		if value > math.MaxInt64 {
			return talon.Value{}, fmt.Errorf("uint64 value %d exceeds Talon INTEGER range", value)
		}
		return talon.IntegerValue(int64(value)), nil
	case uint:
		if uint64(value) > math.MaxInt64 {
			return talon.Value{}, fmt.Errorf("uint value %d exceeds Talon INTEGER range", value)
		}
		return talon.IntegerValue(int64(value)), nil
	case uint32:
		return talon.IntegerValue(int64(value)), nil
	case uint16:
		return talon.IntegerValue(int64(value)), nil
	case uint8:
		return talon.IntegerValue(int64(value)), nil
	case bool:
		return talon.BooleanValue(value), nil
	case float64:
		return talon.FloatValue(value)
	case float32:
		return talon.FloatValue(float64(value))
	case string:
		return talon.TextValue(value)
	case []byte:
		if value == nil {
			return talon.NullValue(), nil
		}
		return talon.BlobValue(value), nil
	case json.RawMessage:
		if len(value) == 0 {
			return talon.NullValue(), nil
		}
		return talon.JSONValue(value)
	case time.Time:
		return talon.TimestampValue(value.UnixMilli()), nil
	case driver.Valuer:
		if rv := reflect.ValueOf(value); rv.Kind() == reflect.Ptr && rv.IsNil() {
			return talon.NullValue(), nil
		}
		converted, err := value.Value()
		if err != nil {
			return talon.Value{}, err
		}
		return convertParam(converted)
	}

	rv := reflect.ValueOf(input)
	if !rv.IsValid() {
		return talon.NullValue(), nil
	}
	if rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return talon.NullValue(), nil
		}
		return convertParam(rv.Elem().Interface())
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return talon.IntegerValue(rv.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u := rv.Uint()
		if u > math.MaxInt64 {
			return talon.Value{}, fmt.Errorf("Go type %T value %d exceeds Talon INTEGER range", input, u)
		}
		return talon.IntegerValue(int64(u)), nil
	case reflect.Bool:
		return talon.BooleanValue(rv.Bool()), nil
	case reflect.Float32, reflect.Float64:
		return talon.FloatValue(rv.Float())
	case reflect.String:
		return talon.TextValue(rv.String())
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			if rv.IsNil() {
				return talon.NullValue(), nil
			}
			return talon.BlobValue(rv.Bytes()), nil
		}
	}
	return talon.Value{}, fmt.Errorf("Go type %T has no exact Talon SQL mapping", input)
}

type nativeRows struct {
	columns []string
	values  []talon.Row
	next    int
}

func (r *nativeRows) Columns() []string { return append([]string(nil), r.columns...) }
func (r *nativeRows) Close() error      { r.values = nil; return nil }

func (r *nativeRows) sampleKind(index int) (talon.ValueKind, bool) {
	if index < 0 {
		return talon.KindNull, false
	}
	for _, row := range r.values {
		if index >= len(row) {
			continue
		}
		if row[index].Kind() != talon.KindNull {
			return row[index].Kind(), true
		}
	}
	return talon.KindNull, false
}

func (r *nativeRows) ColumnTypeDatabaseTypeName(index int) string {
	kind, ok := r.sampleKind(index)
	if !ok {
		return "TEXT"
	}
	switch kind {
	case talon.KindInteger:
		return "BIGINT"
	case talon.KindFloat:
		return "DOUBLE"
	case talon.KindText:
		return "TEXT"
	case talon.KindBlob:
		return "BLOB"
	case talon.KindBoolean:
		return "BOOLEAN"
	case talon.KindJSON:
		return "JSONB"
	case talon.KindTimestamp:
		return "TIMESTAMP"
	case talon.KindDate:
		return "DATE"
	case talon.KindTime:
		return "TIME"
	case talon.KindDecimal:
		return "DECIMAL"
	default:
		return "TEXT"
	}
}

func (r *nativeRows) ColumnTypeScanType(index int) reflect.Type {
	kind, ok := r.sampleKind(index)
	if !ok {
		return reflect.TypeOf(new(any)).Elem()
	}
	switch kind {
	case talon.KindInteger:
		return reflect.TypeOf(int64(0))
	case talon.KindFloat:
		return reflect.TypeOf(float64(0))
	case talon.KindText, talon.KindDecimal, talon.KindTime:
		return reflect.TypeOf("")
	case talon.KindBlob, talon.KindJSON:
		return reflect.TypeOf([]byte(nil))
	case talon.KindBoolean:
		return reflect.TypeOf(false)
	case talon.KindTimestamp, talon.KindDate:
		return reflect.TypeOf(time.Time{})
	default:
		return reflect.TypeOf("")
	}
}

func (r *nativeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.values) {
		return io.EOF
	}
	for column, value := range r.values[r.next] {
		converted, err := sqlValue(value)
		if err != nil {
			return fmt.Errorf("talon: row %d column %d: %w", r.next, column, err)
		}
		dest[column] = converted
	}
	r.next++
	return nil
}

func sqlValue(value talon.Value) (driver.Value, error) {
	switch value.Kind() {
	case talon.KindNull:
		return nil, nil
	case talon.KindInteger:
		n, _ := value.Integer()
		return n, nil
	case talon.KindFloat:
		n, _ := value.Float64()
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, errors.New("non-finite float")
		}
		return n, nil
	case talon.KindText:
		s, _ := value.String()
		return s, nil
	case talon.KindBlob:
		b, _ := value.Blob()
		return b, nil
	case talon.KindBoolean:
		b, _ := value.Boolean()
		return b, nil
	case talon.KindJSON:
		b, _ := value.JSON()
		return []byte(b), nil
	case talon.KindTimestamp:
		n, _ := value.Timestamp()
		return time.UnixMilli(n).UTC(), nil
	case talon.KindDate:
		n, _ := value.Date()
		return time.Unix(int64(n)*86400, 0).UTC(), nil
	case talon.KindTime:
		n, _ := value.Time()
		return formatTimeNanos(n), nil
	case talon.KindDecimal:
		coefficient, scale, _ := value.Decimal()
		return decimalText(coefficient, scale), nil
	case talon.KindVector:
		vector, _ := value.Vector()
		b, err := json.Marshal(vector)
		return string(b), err
	case talon.KindGeoPoint:
		point, _ := value.GeoPoint()
		b, err := json.Marshal(point)
		return string(b), err
	default:
		return nil, fmt.Errorf("unsupported native value kind %d", value.Kind())
	}
}

func formatTimeNanos(nanos int64) string {
	if nanos < 0 {
		nanos = 0
	}
	totalSeconds := nanos / int64(time.Second)
	remNanos := nanos % int64(time.Second)
	hours := totalSeconds / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	if remNanos == 0 {
		return fmt.Sprintf("%02d:%02d:%02d", hours, minutes, seconds)
	}
	frac := strings.TrimRight(fmt.Sprintf("%09d", remNanos), "0")
	return fmt.Sprintf("%02d:%02d:%02d.%s", hours, minutes, seconds, frac)
}

func decimalText(coefficient *big.Int, scale uint8) string {
	negative := coefficient.Sign() < 0
	digits := new(big.Int).Abs(coefficient).String()
	if int(scale) >= len(digits) {
		digits = strings.Repeat("0", int(scale)+1-len(digits)) + digits
	}
	if scale > 0 {
		pos := len(digits) - int(scale)
		digits = digits[:pos] + "." + digits[pos:]
	}
	if negative {
		return "-" + digits
	}
	return digits
}
