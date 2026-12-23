// Package goframe registers a GoFrame v2 gdb driver backed by Talon's
// embedded, signed native SDK. It does not use Talon Server or PgWire.
package goframe

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	talon "github.com/darkmice/talon-sdk-go"
	"github.com/gogf/gf/v2/database/gdb"
	"github.com/gogf/gf/v2/os/gtime"
)

const DriverName = "talon"

var (
	identifier                   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	ErrResultMetadataUnavailable = errors.New("talon native SQL did not report a generated insert ID")
	ErrTransactionsUnavailable   = errors.New("loaded Talon Core lacks native SQL session capability")
	activeTxMu                   sync.RWMutex
	activeTxByDB                 = make(map[*sql.DB]gdb.TX)
)

type Driver struct {
	*gdb.Core
	poolMu          sync.Mutex
	maxOpenOverride *int
	maxIdleOverride *int
}

func init() {
	if err := gdb.Register(DriverName, &Driver{}); err != nil {
		panic(err)
	}
}

func (d *Driver) New(core *gdb.Core, _ *gdb.ConfigNode) (gdb.DB, error) {
	// Driver.Open chooses the default after attesting shared ownership. Setting
	// a default here would erase an explicit ConfigNode pool limit.
	return &Driver{Core: core}, nil
}

// SetMaxOpenConnCount records GoFrame's dynamic setting so Driver.Open can
// distinguish it from the native driver's capability-based default.
func (d *Driver) SetMaxOpenConnCount(n int) {
	d.poolMu.Lock()
	d.maxOpenOverride = &n
	d.poolMu.Unlock()
	d.Core.SetMaxOpenConnCount(n)
}

func (d *Driver) SetMaxIdleConnCount(n int) {
	d.poolMu.Lock()
	d.maxIdleOverride = &n
	d.poolMu.Unlock()
	d.Core.SetMaxIdleConnCount(n)
}

type activeTxLinkKey struct{}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (d *Driver) GetChars() (string, string) { return "`", "`" }

// DoCommit tracks the active explicit transaction keyed by the underlying
// *sql.DB pool (shared across GoFrame's Core.Ctx Driver clones) so metadata
// queries (`SHOW TABLES` / `DESCRIBE`) never deadlock or contend with the
// single native transaction slot even when `tx.Model().Ctx(plainCtx)` drops
// TXFromCtx.
func (d *Driver) DoCommit(ctx context.Context, in gdb.DoCommitInput) (gdb.DoCommitOutput, error) {
	out, err := d.Core.DoCommit(ctx, in)
	switch in.Type {
	case gdb.SqlTypeBegin:
		if err == nil && out.Tx != nil {
			if txCtx := out.Tx.GetCtx(); txCtx != nil && gdb.TXFromCtx(txCtx, d.GetGroup()) == nil {
				out.Tx.Ctx(gdb.WithTX(txCtx, out.Tx))
			}
			pool := in.Db
			if pool == nil {
				pool, _ = d.Master()
			}
			if pool != nil {
				activeTxMu.Lock()
				activeTxByDB[pool] = out.Tx
				activeTxMu.Unlock()
			}
		}
	case gdb.SqlTypeTXCommit, gdb.SqlTypeTXRollback:
		activeTxMu.Lock()
		for pool, tx := range activeTxByDB {
			if tx == nil || tx.IsClosed() || (in.Tx != nil && tx.GetSqlTX() == in.Tx) {
				delete(activeTxByDB, pool)
			}
		}
		activeTxMu.Unlock()
	}
	return out, err
}

// DoQuery normalizes json.RawMessage and named []byte aliases before GoFrame's
// slice-argument expansion (`FormatSqlBeforeExecuting`) can split them into
// individual byte placeholders or rewrite empty slices to `WHERE 0=1`.
func (d *Driver) DoQuery(ctx context.Context, link gdb.Link, sql string, args ...any) (gdb.Result, error) {
	normArgs, err := normalizeQueryArgs(args)
	if err != nil {
		return nil, err
	}
	return d.Core.DoQuery(ctx, link, sql, normArgs...)
}

// DoExec applies the same byte/JSON argument normalization as DoQuery before
// delegating to GoFrame's Core.
func (d *Driver) DoExec(ctx context.Context, link gdb.Link, sql string, args ...any) (sql.Result, error) {
	normArgs, err := normalizeQueryArgs(args)
	if err != nil {
		return nil, err
	}
	return d.Core.DoExec(ctx, link, sql, normArgs...)
}

// DoUpdate propagates active transaction links into ctx for TableFields lookups.
func (d *Driver) DoUpdate(ctx context.Context, link gdb.Link, table string, data any, condition string, args ...any) (sql.Result, error) {
	if link != nil && link.IsTransaction() {
		ctx = context.WithValue(ctx, activeTxLinkKey{}, link)
	}
	return d.Core.DoUpdate(ctx, link, table, data, condition, args...)
}

// DoDelete propagates active transaction links into ctx for TableFields lookups.
func (d *Driver) DoDelete(ctx context.Context, link gdb.Link, table string, condition string, args ...any) (sql.Result, error) {
	if link != nil && link.IsTransaction() {
		ctx = context.WithValue(ctx, activeTxLinkKey{}, link)
	}
	return d.Core.DoDelete(ctx, link, table, condition, args...)
}

func normalizeQueryArgs(args []any) ([]any, error) {
	if len(args) == 0 {
		return args, nil
	}
	var out []any
	for i, arg := range args {
		replacement, changed, err := normalizeSingleQueryArg(arg)
		if err != nil {
			return nil, fmt.Errorf("talon: parameter %d: %w", i+1, err)
		}
		if changed {
			if out == nil {
				out = make([]any, len(args))
				copy(out, args)
			}
			out[i] = replacement
		}
	}
	if out != nil {
		return out, nil
	}
	return args, nil
}

func normalizeSingleQueryArg(arg any) (any, bool, error) {
	if arg == nil {
		return nil, false, nil
	}
	switch v := arg.(type) {
	case []byte, talon.Value, gdb.Raw, *gdb.Raw, string, time.Time, *time.Time, gtime.Time, *gtime.Time:
		return arg, false, nil
	case json.RawMessage:
		if len(bytes.TrimSpace(v)) == 0 {
			return nil, true, nil
		}
		tv, err := talon.JSONValue(v)
		return tv, true, err
	case *json.RawMessage:
		if v == nil || len(bytes.TrimSpace(*v)) == 0 {
			return nil, true, nil
		}
		tv, err := talon.JSONValue(*v)
		return tv, true, err
	}
	rv := reflect.ValueOf(arg)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil, true, nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
		if rv.Type() == reflect.TypeOf(json.RawMessage(nil)) {
			raw := rv.Bytes()
			if len(bytes.TrimSpace(raw)) == 0 {
				return nil, true, nil
			}
			tv, err := talon.JSONValue(raw)
			return tv, true, err
		}
		if rv.IsNil() {
			return nil, true, nil
		}
		return rv.Bytes(), true, nil
	}
	return arg, false, nil
}

// DoFilter rewrites MySQL-style `LIMIT offset, count` to standard
// `LIMIT count OFFSET offset` for JOIN/CTE/window pagination and rejects
// unsupported row-locking clauses instead of silently ignoring them.
func (d *Driver) DoFilter(ctx context.Context, link gdb.Link, sql string, args []any) (string, []any, error) {
	if err := checkUnsupportedLockClauses(sql); err != nil {
		return "", nil, err
	}
	filtered := rewriteOffsetCommaLimit(sql)
	return d.Core.DoFilter(ctx, link, filtered, args)
}

// CheckLocalTypeForField aligns Talon's 64-bit Integer and exact Decimal
// metadata with GoFrame's local types and `gf gen dao` code generation.
func (d *Driver) CheckLocalTypeForField(ctx context.Context, fieldType string, fieldValue any) (gdb.LocalType, error) {
	lower := strings.ToLower(strings.TrimSpace(fieldType))
	switch {
	case lower == "integer" || strings.HasPrefix(lower, "bigint"):
		return gdb.LocalTypeInt64, nil
	case strings.HasPrefix(lower, "decimal"):
		return gdb.LocalTypeString, nil
	default:
		return d.Core.CheckLocalTypeForField(ctx, fieldType, fieldValue)
	}
}

// ConvertValueForLocal preserves sub-second precision on Talon TIME strings
// instead of truncating through GoFrame's H:i:s formatter.
func (d *Driver) ConvertValueForLocal(ctx context.Context, fieldType string, fieldValue any) (any, error) {
	if strings.EqualFold(strings.TrimSpace(fieldType), "time") {
		if s, ok := fieldValue.(string); ok {
			return s, nil
		}
	}
	return d.Core.ConvertValueForLocal(ctx, fieldType, fieldValue)
}

// ConvertValueForField preserves typed talon.Value parameters and converts
// Go values into Talon's strict native SQL types (JSONB, DATE, TIME, DECIMAL)
// when table schema metadata is available.
func (d *Driver) ConvertValueForField(ctx context.Context, fieldType string, fieldValue any) (any, error) {
	if fieldValue == nil {
		return nil, nil
	}
	switch fieldValue.(type) {
	case talon.Value, gdb.Raw, *gdb.Raw, gdb.Counter, *gdb.Counter:
		return fieldValue, nil
	}
	// Unwrap driver.Valuer (such as sql.NullString) before pointer dereference
	// and column-specific conversion, while keeping time.Time/gtime.Time direct.
	switch fieldValue.(type) {
	case time.Time, *time.Time, gtime.Time, *gtime.Time:
	default:
		if rv := reflect.ValueOf(fieldValue); rv.Kind() == reflect.Ptr && rv.IsNil() {
			return nil, nil
		}
		if valuer, ok := fieldValue.(driver.Valuer); ok {
			unwrapped, err := valuer.Value()
			if err != nil {
				return nil, err
			}
			if unwrapped == nil {
				return nil, nil
			}
			fieldValue = unwrapped
		}
	}
	// Dereference pointers (including multi-level pointers) so *string / *[]byte /
	// *time.Time follow identical semantics to their value counterparts.
	for {
		rv := reflect.ValueOf(fieldValue)
		if !rv.IsValid() {
			return nil, nil
		}
		if rv.Kind() != reflect.Ptr {
			break
		}
		if rv.IsNil() {
			return nil, nil
		}
		fieldValue = rv.Elem().Interface()
		switch fieldValue.(type) {
		case talon.Value, gdb.Raw, gdb.Counter:
			return fieldValue, nil
		}
	}
	lower := strings.ToLower(strings.TrimSpace(fieldType))
	if tv, ok := extractTimeValue(fieldValue); ok && tv.IsZero() {
		return nil, nil
	}
	switch {
	case strings.Contains(lower, "json"):
		return convertJSONFieldValue(fieldValue)
	case lower == "date":
		if tv, ok := extractTimeValue(fieldValue); ok {
			y, m, day := tv.Date()
			days := floorDiv(time.Date(y, m, day, 0, 0, 0, 0, time.UTC).Unix(), 86400)
			if days < math.MinInt32 || days > math.MaxInt32 {
				return nil, fmt.Errorf("talon: date %v out of range", tv)
			}
			return talon.DateValue(int32(days)), nil
		}
	case lower == "time":
		if tv, ok := extractTimeValue(fieldValue); ok {
			h, m, s := tv.Clock()
			nanos := (int64(h)*3600+int64(m)*60+int64(s))*int64(time.Second) + int64(tv.Nanosecond())
			return talon.TimeValue(nanos)
		}
	case strings.HasPrefix(lower, "decimal"):
		if rv := reflect.ValueOf(fieldValue); rv.Kind() == reflect.String {
			s := rv.String()
			if strings.TrimSpace(s) == "" {
				return nil, nil
			}
			return parseExactDecimal(s)
		}
	}
	return d.Core.ConvertValueForField(ctx, fieldType, fieldValue)
}

func convertJSONFieldValue(fieldValue any) (any, error) {
	switch v := fieldValue.(type) {
	case json.RawMessage:
		if len(bytes.TrimSpace(v)) == 0 {
			return nil, nil
		}
		return talon.JSONValue(v)
	case []byte:
		if len(bytes.TrimSpace(v)) == 0 {
			return nil, nil
		}
		return talon.JSONValue(v)
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		return talon.JSONValue([]byte(v))
	default:
		b, err := json.Marshal(fieldValue)
		if err != nil {
			return nil, err
		}
		return talon.JSONValue(b)
	}
}

func extractTimeValue(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, true
	case *time.Time:
		if t == nil {
			return time.Time{}, true
		}
		return *t, true
	case gtime.Time:
		return t.Time, true
	case *gtime.Time:
		if t == nil {
			return time.Time{}, true
		}
		return t.Time, true
	default:
		return time.Time{}, false
	}
}

func floorDiv(a, b int64) int64 {
	q := a / b
	r := a % b
	if r < 0 {
		q--
	}
	return q
}

func parseExactDecimal(literal string) (talon.Value, error) {
	s := strings.TrimSpace(literal)
	if s == "" {
		return talon.Value{}, errors.New("talon: empty decimal literal")
	}
	neg := false
	if s[0] == '-' {
		neg = true
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 || len(parts[0]) == 0 {
		return talon.Value{}, fmt.Errorf("talon: invalid decimal %q", literal)
	}
	scale := 0
	digits := parts[0]
	if len(parts) == 2 {
		if len(parts[1]) == 0 {
			return talon.Value{}, fmt.Errorf("talon: invalid decimal %q", literal)
		}
		scale = len(parts[1])
		digits += parts[1]
	}
	if scale > 38 {
		return talon.Value{}, fmt.Errorf("talon: decimal scale out of range in %q", literal)
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return talon.Value{}, fmt.Errorf("talon: invalid decimal %q", literal)
		}
	}
	coeff, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return talon.Value{}, fmt.Errorf("talon: invalid decimal %q", literal)
	}
	if neg {
		coeff.Neg(coeff)
	}
	return talon.DecimalValue(coeff, uint8(scale))
}

// DoInsert supplies Talon's explicit conflict target for GoFrame Save.
func (d *Driver) DoInsert(ctx context.Context, link gdb.Link, table string, list gdb.List, option gdb.DoInsertOption) (sql.Result, error) {
	if link != nil && link.IsTransaction() {
		ctx = context.WithValue(ctx, activeTxLinkKey{}, link)
	}
	if option.InsertOption == gdb.InsertOptionSave && len(option.OnConflict) == 0 {
		fields, err := d.tableFields(ctx, link, table)
		if err != nil {
			return nil, err
		}
		for _, field := range fields {
			if field.Key == "PRI" {
				option.OnConflict = append(option.OnConflict, field.Name)
			}
		}
		sort.Slice(option.OnConflict, func(i, j int) bool { return fields[option.OnConflict[i]].Index < fields[option.OnConflict[j]].Index })
		if len(option.OnConflict) == 0 {
			return nil, errors.New("talon: Save requires a primary key or explicit OnConflict")
		}
	}
	return d.Core.DoInsert(ctx, link, table, list, option)
}

// FormatUpsert emits Talon's native ON CONFLICT syntax.
func (d *Driver) FormatUpsert(columns []string, _ gdb.List, option gdb.DoInsertOption) (string, error) {
	if len(option.OnConflict) == 0 {
		return "", errors.New("talon: Save requires a conflict target")
	}
	quoted := func(names []string) (string, error) {
		result := make([]string, len(names))
		for i, name := range names {
			if !identifier.MatchString(name) {
				return "", fmt.Errorf("talon: invalid column identifier %q", name)
			}
			result[i] = "`" + name + "`"
		}
		return strings.Join(result, ","), nil
	}
	target, err := quoted(option.OnConflict)
	if err != nil {
		return "", err
	}
	assignments := make([]string, 0, len(columns))
	if option.OnDuplicateStr != "" {
		assignments = append(assignments, option.OnDuplicateStr)
	} else if len(option.OnDuplicateMap) != 0 {
		keys := make([]string, 0, len(option.OnDuplicateMap))
		for key := range option.OnDuplicateMap {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, target := range keys {
			if !identifier.MatchString(target) {
				return "", fmt.Errorf("talon: invalid column identifier %q", target)
			}
			switch expr := option.OnDuplicateMap[target].(type) {
			case gdb.Raw:
				assignments = append(assignments, "`"+target+"`="+string(expr))
			case *gdb.Raw:
				if expr == nil {
					return "", errors.New("talon: nil Raw expression in OnDuplicate map")
				}
				assignments = append(assignments, "`"+target+"`="+string(*expr))
			case gdb.Counter:
				col := expr.Field
				if col == "" {
					col = target
				}
				if !identifier.MatchString(col) {
					return "", fmt.Errorf("talon: invalid column identifier %q", col)
				}
				op, val := "+", expr.Value
				if val < 0 {
					op, val = "-", -val
				}
				assignments = append(assignments, fmt.Sprintf("`%s`=`%s`%s%v", target, col, op, val))
			case *gdb.Counter:
				if expr == nil {
					return "", errors.New("talon: nil Counter expression in OnDuplicate map")
				}
				col := expr.Field
				if col == "" {
					col = target
				}
				if !identifier.MatchString(col) {
					return "", fmt.Errorf("talon: invalid column identifier %q", col)
				}
				op, val := "+", expr.Value
				if val < 0 {
					op, val = "-", -val
				}
				assignments = append(assignments, fmt.Sprintf("`%s`=`%s`%s%v", target, col, op, val))
			default:
				source := fmt.Sprint(expr)
				if !identifier.MatchString(source) {
					return "", errors.New("talon: OnDuplicate map requires column names; use Raw with Talon SQL for expressions")
				}
				assignments = append(assignments, "`"+target+"`=EXCLUDED.`"+source+"`")
			}
		}
	} else {
		for _, column := range columns {
			if !identifier.MatchString(column) {
				return "", fmt.Errorf("talon: invalid column identifier %q", column)
			}
			conflictColumn := false
			for _, target := range option.OnConflict {
				conflictColumn = conflictColumn || strings.EqualFold(target, column)
			}
			if conflictColumn || d.IsSoftCreatedFieldName(column) {
				continue
			}
			assignments = append(assignments, "`"+column+"`=EXCLUDED.`"+column+"`")
		}
	}
	if len(assignments) == 0 {
		return "", errors.New("talon: Save has no updatable columns")
	}
	return "ON CONFLICT (" + target + ") DO UPDATE SET " + strings.Join(assignments, ","), nil
}

// Open uses ConfigNode.Name as an absolute local database path. Native trust
// policy is read and enforced by talon.Open, before the Core library is loaded.
func (d *Driver) Open(node *gdb.ConfigNode) (*sql.DB, error) {
	if node == nil || !filepath.IsAbs(node.Name) {
		return nil, errors.New("talon: ConfigNode.Name must be an absolute native database path")
	}
	if node.Host != "" || node.Port != "" || node.User != "" || node.Pass != "" || node.Link != "" || node.Extra != "" {
		return nil, errors.New("talon: native adapter accepts only Type and Name, not server connection fields")
	}
	// Probe the loaded, signed Core before setting GoFrame's pool size. Its
	// dynamic config is applied after Open returns and would otherwise override
	// the sql.DB limit below. Existing artifacts stay at one native connection.
	probe, err := talon.Open(node.Name)
	if err != nil {
		return nil, err
	}
	shared := probe.RequireCapability("native_shared_core") == nil
	probe.Close()
	maxConns := 1
	if shared {
		maxConns = 4
	}
	d.poolMu.Lock()
	requestedOpen, requestedIdle := node.MaxOpenConnCount, node.MaxIdleConnCount
	if d.maxOpenOverride != nil {
		requestedOpen = *d.maxOpenOverride
	}
	if d.maxIdleOverride != nil {
		requestedIdle = *d.maxIdleOverride
	}
	d.poolMu.Unlock()
	if shared && requestedOpen > 0 && requestedOpen < maxConns {
		maxConns = requestedOpen
	}
	idleConns := maxConns
	if requestedIdle > 0 && requestedIdle < idleConns {
		idleConns = requestedIdle
	}
	if d.Core != nil {
		d.Core.SetMaxOpenConnCount(maxConns)
		d.Core.SetMaxIdleConnCount(idleConns)
	}
	db := sql.OpenDB(nativeConnector{path: node.Name})
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(idleConns)
	return db, nil
}

// Tables and TableFields read Talon's native schema commands, not a server
// catalog. Native SQL has no named-schema selector.
func (d *Driver) Tables(ctx context.Context, schema ...string) ([]string, error) {
	if err := d.checkSchema(schema); err != nil {
		return nil, err
	}
	rows, err := d.queryCatalog(ctx, nil, "SHOW TABLES")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var table, kind string
		if err := rows.Scan(&table, &kind); err != nil {
			return nil, err
		}
		tables = append(tables, table)
	}
	return tables, rows.Err()
}

func (d *Driver) TableFields(ctx context.Context, table string, schema ...string) (map[string]*gdb.TableField, error) {
	return d.tableFields(ctx, nil, table, schema...)
}

func (d *Driver) tableFields(ctx context.Context, link gdb.Link, table string, schema ...string) (map[string]*gdb.TableField, error) {
	if err := d.checkSchema(schema); err != nil {
		return nil, err
	}
	// GoFrame passes its own quoted table name to DoInsert when Model.Save
	// needs the primary key. Strip only one complete pair of driver quotes;
	// the identifier check below still rejects expressions and schemas.
	if strings.HasPrefix(table, "`") && strings.HasSuffix(table, "`") && len(table) >= 2 {
		table = table[1 : len(table)-1]
	}
	if !identifier.MatchString(table) {
		return nil, fmt.Errorf("talon: invalid table identifier %q", table)
	}
	rows, err := d.queryCatalog(ctx, link, "DESCRIBE `"+table+"`")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields := make(map[string]*gdb.TableField)
	for rows.Next() {
		var name, kind, primary, nullable, foreign, comment string
		var defaultValue sql.NullString
		if err := rows.Scan(&name, &kind, &primary, &nullable, &defaultValue, &foreign, &comment); err != nil {
			return nil, err
		}
		if name == "" {
			return nil, errors.New("talon: DESCRIBE returned an empty column name")
		}
		key := ""
		if strings.EqualFold(primary, "YES") {
			key = "PRI"
		}
		field := &gdb.TableField{Index: len(fields), Name: name, Type: kind,
			Null: strings.EqualFold(nullable, "YES"), Key: key, Comment: comment}
		if defaultValue.Valid {
			field.Default = defaultValue.String
		}
		fields[name] = field
	}
	return fields, rows.Err()
}

func (d *Driver) queryCatalog(ctx context.Context, link gdb.Link, statement string) (*sql.Rows, error) {
	querier, fromActiveTx, err := d.catalogQuerier(ctx, link)
	if err != nil {
		return nil, err
	}
	rows, err := querier.QueryContext(ctx, statement)
	if err != nil && fromActiveTx && errors.Is(err, sql.ErrTxDone) {
		// Active transaction closed concurrently between lookup and dispatch.
		db, masterErr := d.Master()
		if masterErr != nil {
			return nil, masterErr
		}
		return db.QueryContext(ctx, statement)
	}
	return rows, err
}

func (d *Driver) catalogQuerier(ctx context.Context, link gdb.Link) (sqlQuerier, bool, error) {
	if link != nil && link.IsTransaction() {
		return link, false, nil
	}
	if ctx != nil {
		if ctxLink, ok := ctx.Value(activeTxLinkKey{}).(gdb.Link); ok && ctxLink != nil && ctxLink.IsTransaction() {
			return ctxLink, false, nil
		}
		if d.Core != nil {
			if tx := gdb.TXFromCtx(ctx, d.GetGroup()); tx != nil && !tx.IsClosed() && tx.GetSqlTX() != nil {
				return tx.GetSqlTX(), false, nil
			}
		}
	}
	db, err := d.Master()
	if err != nil {
		return nil, false, err
	}
	activeTxMu.RLock()
	activeTx := activeTxByDB[db]
	activeTxMu.RUnlock()
	if activeTx != nil && !activeTx.IsClosed() && activeTx.GetSqlTX() != nil {
		return activeTx.GetSqlTX(), true, nil
	}
	return db, false, nil
}

func (d *Driver) checkSchema(schema []string) error {
	defaultName := ""
	if d != nil && d.Core != nil {
		if cfg := d.GetConfig(); cfg != nil {
			defaultName = cfg.Name
		}
	}
	for _, name := range schema {
		if name != "" && name != defaultName {
			return errors.New("talon: named schemas are unsupported")
		}
	}
	return nil
}
