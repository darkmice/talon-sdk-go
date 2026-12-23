package goframe

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	talon "github.com/darkmice/talon-sdk-go"
	"github.com/gogf/gf/v2/database/gdb"
	"github.com/gogf/gf/v2/os/gtime"
)

func TestNativeSavepointStatementsNormalizedAndValidated(t *testing.T) {
	fake := new(fakeNative)
	conn := &nativeConn{db: fake}

	cases := []struct {
		input string
		want  string
	}{
		{"SAVEPOINT sp1", "SAVEPOINT sp1"},
		{"SAVEPOINT `transaction0`", "SAVEPOINT transaction0"},
		{"RELEASE SAVEPOINT `transaction0`", "RELEASE SAVEPOINT transaction0"},
		{"RELEASE transaction0", "RELEASE SAVEPOINT transaction0"},
		{"ROLLBACK TO SAVEPOINT `transaction0`", "ROLLBACK TO SAVEPOINT transaction0"},
		{"ROLLBACK TO sp1;", "ROLLBACK TO SAVEPOINT sp1"},
		{"ROLLBACK WORK TO SAVEPOINT sp1", "ROLLBACK TO SAVEPOINT sp1"},
	}
	for _, tc := range cases {
		if _, err := conn.ExecContext(context.Background(), tc.input, nil); err != nil {
			t.Fatalf("%q failed: %v", tc.input, err)
		}
	}
	if len(fake.execCalls) != len(cases) {
		t.Fatalf("execCalls=%v", fake.execCalls)
	}
	for i, tc := range cases {
		if fake.execCalls[i] != tc.want {
			t.Fatalf("case %d: got %q, want %q", i, fake.execCalls[i], tc.want)
		}
	}

	// Plain transaction boundaries, multi-statements, and parameterized savepoints stay rejected.
	for _, bad := range []string{
		"BEGIN",
		"COMMIT",
		"ROLLBACK",
		"SAVEPOINT sp1; DROP TABLE users",
		"SAVEPOINT `bad-name`",
	} {
		if _, err := conn.ExecContext(context.Background(), bad, nil); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
	if _, err := conn.ExecContext(context.Background(), "SAVEPOINT sp1", []driver.NamedValue{{Ordinal: 1, Value: "x"}}); err == nil {
		t.Fatal("parameterized SAVEPOINT was accepted")
	}
}

func TestNativeExecAllowsSemicolonAndReturningInsideStringLiterals(t *testing.T) {
	affected := uint64(1)
	fake := &fakeNative{result: talon.SQLResult{AffectedRows: &affected}}
	conn := &nativeConn{db: fake}

	for _, stmt := range []string{
		"INSERT INTO logs (ua) VALUES ('Mozilla/5.0 (Macintosh; Intel Mac OS X)')",
		"INSERT INTO notes (body) VALUES ('client is returning soon; ok')",
	} {
		if _, err := conn.ExecContext(context.Background(), stmt, nil); err != nil {
			t.Fatalf("valid literal statement %q rejected: %v", stmt, err)
		}
	}
	if len(fake.queryCalls) != 2 {
		t.Fatalf("queryCalls=%v", fake.queryCalls)
	}

	if _, err := conn.ExecContext(context.Background(), "INSERT INTO notes (body) VALUES ('x') RETURNING id", nil); err == nil {
		t.Fatal("real RETURNING clause was accepted in Exec")
	}
}

func TestConvertParamSupportsCommonGoTypesAndPointers(t *testing.T) {
	type customStatus int32
	type customProvider string

	strVal := "hello"
	var nilStr *string
	var nilTime *gtime.Time
	var nilBytes []byte
	statusVal := customStatus(2)
	providerVal := customProvider("email")

	tests := []struct {
		name  string
		input interface{}
		kind  talon.ValueKind
	}{
		{"int8", int8(-8), talon.KindInteger},
		{"int16", int16(16), talon.KindInteger},
		{"int32", int32(32), talon.KindInteger},
		{"uint", uint(7), talon.KindInteger},
		{"uint8", uint8(8), talon.KindInteger},
		{"uint16", uint16(16), talon.KindInteger},
		{"uint32", uint32(32), talon.KindInteger},
		{"uint64", uint64(64), talon.KindInteger},
		{"float32", float32(1.5), talon.KindFloat},
		{"json.RawMessage", json.RawMessage(`{"k":"v"}`), talon.KindJSON},
		{"empty json.RawMessage", json.RawMessage(nil), talon.KindNull},
		{"nil bytes", nilBytes, talon.KindNull},
		{"string ptr", &strVal, talon.KindText},
		{"nil string ptr", nilStr, talon.KindNull},
		{"nil gtime ptr", nilTime, talon.KindNull},
		{"custom int enum", statusVal, talon.KindInteger},
		{"custom string enum", providerVal, talon.KindText},
		{"custom int enum ptr", &statusVal, talon.KindInteger},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := convertParam(tc.input)
			if err != nil {
				t.Fatalf("convertParam(%T) failed: %v", tc.input, err)
			}
			if got.Kind() != tc.kind {
				t.Fatalf("kind=%v, want %v", got.Kind(), tc.kind)
			}
		})
	}

	if _, err := convertParam(uint64(math.MaxInt64) + 1); err == nil {
		t.Fatal("uint64 overflow was accepted")
	}
	if _, err := convertParam(struct{ A int }{A: 1}); err == nil {
		t.Fatal("arbitrary struct was accepted")
	}
}

func TestSQLValueConvertsTemporalTypesAndColumnMeta(t *testing.T) {
	ts := time.Date(2026, 12, 23, 15, 4, 5, 678_000_000, time.UTC)
	gotTS, err := sqlValue(talon.TimestampValue(ts.UnixMilli()))
	if err != nil {
		t.Fatal(err)
	}
	if parsed, ok := gotTS.(time.Time); !ok || !parsed.Equal(ts) {
		t.Fatalf("timestamp=%T(%v), want %v", gotTS, gotTS, ts)
	}

	// 2026-12-23 is 20810 days since 1970-01-01.
	wantDate := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	days := int32(wantDate.Unix() / 86400)
	gotDate, err := sqlValue(talon.DateValue(days))
	if err != nil {
		t.Fatal(err)
	}
	if parsed, ok := gotDate.(time.Time); !ok || !parsed.Equal(wantDate) {
		t.Fatalf("date=%T(%v), want %v", gotDate, gotDate, wantDate)
	}

	tmVal, err := talon.TimeValue((15*3600+4*60+5)*int64(time.Second) + 500_000_000)
	if err != nil {
		t.Fatal(err)
	}
	gotTime, err := sqlValue(tmVal)
	if err != nil || gotTime != "15:04:05.5" {
		t.Fatalf("time=%v err=%v", gotTime, err)
	}

	rows := &nativeRows{
		columns: []string{"id", "created_at", "meta"},
		values: []talon.Row{
			{talon.IntegerValue(1), talon.TimestampValue(ts.UnixMilli()), talon.NullValue()},
		},
	}
	if got := rows.ColumnTypeDatabaseTypeName(0); got != "BIGINT" {
		t.Fatalf("col0 dbType=%q", got)
	}
	if got := rows.ColumnTypeDatabaseTypeName(1); got != "TIMESTAMP" {
		t.Fatalf("col1 dbType=%q", got)
	}
	if got := rows.ColumnTypeScanType(1); got != reflect.TypeOf(time.Time{}) {
		t.Fatalf("col1 scanType=%v", got)
	}
}

func TestDriverCheckSchemaFilterAndLocalTypes(t *testing.T) {
	db, err := gdb.New(gdb.ConfigNode{Type: DriverName, Name: "/tmp/talon-goframe-schema-test"})
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{Core: db.GetCore()}

	// checkSchema accepts empty and ConfigNode.Name (returned by Core.GetSchema), rejects others.
	if err := d.checkSchema([]string{"", "/tmp/talon-goframe-schema-test"}); err != nil {
		t.Fatalf("default schema rejected: %v", err)
	}
	if err := d.checkSchema([]string{"other_schema"}); err == nil {
		t.Fatal("distinct named schema accepted")
	}

	// DoFilter rewrites LIMIT offset, count without touching string literals.
	filtered, _, err := d.DoFilter(context.Background(), nil, "SELECT a.id, 'LIMIT 1,2' FROM a JOIN b ON a.id=b.id LIMIT 10, 20", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantSQL := "SELECT a.id, 'LIMIT 1,2' FROM a JOIN b ON a.id=b.id LIMIT 20 OFFSET 10"
	if filtered != wantSQL {
		t.Fatalf("filtered=%q, want %q", filtered, wantSQL)
	}

	// Row locking clauses are rejected outside string literals.
	if _, _, err := d.DoFilter(context.Background(), nil, "SELECT id FROM users WHERE id = ? FOR UPDATE", []any{1}); err == nil {
		t.Fatal("FOR UPDATE was not rejected")
	}
	if _, _, err := d.DoFilter(context.Background(), nil, "SELECT 'FOR UPDATE' AS note FROM users", nil); err != nil {
		t.Fatalf("literal FOR UPDATE was falsely rejected: %v", err)
	}

	// CheckLocalTypeForField maps Talon Integer->int64 and Decimal->string.
	if lt, err := d.CheckLocalTypeForField(context.Background(), "Integer", nil); err != nil || lt != gdb.LocalTypeInt64 {
		t.Fatalf("Integer localType=%q err=%v", lt, err)
	}
	if lt, err := d.CheckLocalTypeForField(context.Background(), "Decimal { precision: 18, scale: 2 }", nil); err != nil || lt != gdb.LocalTypeString {
		t.Fatalf("Decimal localType=%q err=%v", lt, err)
	}

	// FormatUpsert accepts gdb.Raw in OnDuplicateMap.
	upsert, err := d.FormatUpsert([]string{"id", "attempts"}, nil, gdb.DoInsertOption{
		InsertOption: gdb.InsertOptionSave,
		OnConflict:   []string{"id"},
		OnDuplicateMap: map[string]any{
			"attempts": gdb.Raw("attempts + 1"),
		},
	})
	if err != nil || upsert != "ON CONFLICT (`id`) DO UPDATE SET `attempts`=attempts + 1" {
		t.Fatalf("upsert=%q err=%v", upsert, err)
	}
}

func TestSavepointCapabilityCheckPreservesErrorChain(t *testing.T) {
	cause := errors.New("missing session")
	fake := &fakeNative{capability: cause}
	conn := &nativeConn{db: fake}
	_, err := conn.ExecContext(context.Background(), "SAVEPOINT sp1", nil)
	if !errors.Is(err, ErrTransactionsUnavailable) || !errors.Is(err, cause) {
		t.Fatalf("err=%v", err)
	}
}

func TestRollbackToSavepointDispatchesOnCancelledContextAndClosesOnIndeterminate(t *testing.T) {
	fake := new(fakeNative)
	conn := &nativeConn{db: fake}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := conn.ExecContext(cancelled, "ROLLBACK TO SAVEPOINT `sp_cancel`", nil); err != nil {
		t.Fatalf("cancelled ROLLBACK TO SAVEPOINT failed: %v", err)
	}
	if len(fake.execCalls) != 1 || fake.execCalls[0] != "ROLLBACK TO SAVEPOINT sp_cancel" {
		t.Fatalf("execCalls=%v", fake.execCalls)
	}
	// Non-cleanup SAVEPOINT must still honor cancelled context.
	if _, err := conn.ExecContext(cancelled, "SAVEPOINT sp2", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled SAVEPOINT err=%v, want context.Canceled", err)
	}
	// Protocol violation during savepoint marks session invalid/closed.
	fake.execError = &talon.TalonError{Code: talon.CodeProtocolViolation}
	_, err := conn.ExecContext(context.Background(), "RELEASE SAVEPOINT sp1", nil)
	if talon.ErrorCodeOf(err) != talon.CodeResultIndeterminate {
		t.Fatalf("err=%v", err)
	}
	if conn.IsValid() || fake.closed == 0 {
		t.Fatalf("conn not invalidated after indeterminate savepoint outcome")
	}
}

func TestConvertValueForFieldEdgeCases(t *testing.T) {
	db, err := gdb.New(gdb.ConfigNode{Type: DriverName, Name: "/tmp/talon-goframe-cvf-test"})
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{Core: db.GetCore()}
	ctx := context.Background()

	// gdb.Raw and gdb.Counter must pass through untouched even on JSONB/DECIMAL columns.
	rawNull, err := d.ConvertValueForField(ctx, "Jsonb", gdb.Raw("NULL"))
	if err != nil || rawNull != gdb.Raw("NULL") {
		t.Fatalf("rawNull=%#v err=%v", rawNull, err)
	}
	counter := gdb.Counter{Field: "attempts", Value: 1}
	gotCounter, err := d.ConvertValueForField(ctx, "Decimal { precision: 18, scale: 2 }", counter)
	if err != nil || gotCounter != counter {
		t.Fatalf("counter=%#v err=%v", gotCounter, err)
	}

	// sql.NullString unwraps properly on JSONB (NULL vs valid JSON).
	nullJSON, err := d.ConvertValueForField(ctx, "Jsonb", sql.NullString{Valid: false})
	if err != nil || nullJSON != nil {
		t.Fatalf("nullJSON=%#v err=%v", nullJSON, err)
	}
	validJSON, err := d.ConvertValueForField(ctx, "Jsonb", sql.NullString{String: `{"ok":true}`, Valid: true})
	if err != nil {
		t.Fatalf("validJSON err=%v", err)
	}
	if tv, ok := validJSON.(talon.Value); !ok || tv.Kind() != talon.KindJSON {
		t.Fatalf("validJSON=%#v", validJSON)
	}

	// Non-UTC midnight DATE must preserve calendar date (2026-12-24 +0800 -> 2026-12-24, not 2026-12-23).
	cst := time.FixedZone("CST", 8*3600)
	localDate := time.Date(2026, 12, 24, 0, 0, 0, 0, cst)
	gotDate, err := d.ConvertValueForField(ctx, "Date", localDate)
	if err != nil {
		t.Fatalf("localDate err=%v", err)
	}
	tv, ok := gotDate.(talon.Value)
	if !ok || tv.Kind() != talon.KindDate {
		t.Fatalf("gotDate=%#v", gotDate)
	}
	days, _ := tv.Date()
	wantDays := int32(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC).Unix() / 86400)
	if days != wantDays {
		t.Fatalf("date days=%d, want %d (timezone shift bug)", days, wantDays)
	}

	// Strict decimal parser rejects double-sign / trailing-dot / non-digit inputs.
	for _, bad := range []string{"--12", "-+12", "12.", ".5", "12.3a", "12.3.4"} {
		if _, err := parseExactDecimal(bad); err == nil {
			t.Fatalf("invalid decimal %q was accepted", bad)
		}
	}

	// Non-nil *string / *[]byte / whitespace bytes on JSONB must NOT double-encode or base64-encode.
	rawStr := `{"a":1}`
	gotPtrStr, err := d.ConvertValueForField(ctx, "Jsonb", &rawStr)
	if err != nil {
		t.Fatalf("*string JSONB err=%v", err)
	}
	if tv, ok := gotPtrStr.(talon.Value); !ok || tv.Kind() != talon.KindJSON {
		t.Fatalf("*string JSONB=%#v", gotPtrStr)
	} else if jb, _ := tv.JSON(); string(jb) != `{"a":1}` {
		t.Fatalf("*string JSONB corrupted to %s", jb)
	}

	rawBytes := []byte(`{"b":2}`)
	gotPtrBytes, err := d.ConvertValueForField(ctx, "Jsonb", &rawBytes)
	if err != nil {
		t.Fatalf("*[]byte JSONB err=%v", err)
	}
	if tv, ok := gotPtrBytes.(talon.Value); !ok || tv.Kind() != talon.KindJSON {
		t.Fatalf("*[]byte JSONB=%#v", gotPtrBytes)
	} else if jb, _ := tv.JSON(); string(jb) != `{"b":2}` {
		t.Fatalf("*[]byte JSONB corrupted to %s", jb)
	}

	if ws, err := d.ConvertValueForField(ctx, "Jsonb", json.RawMessage("   ")); err != nil || ws != nil {
		t.Fatalf("whitespace json.RawMessage=%#v err=%v", ws, err)
	}

	// Non-nil *string and named string alias on DECIMAL produce exact DecimalValue.
	type moneyStr string
	decPtr := "99.95"
	for _, in := range []any{&decPtr, moneyStr("99.95")} {
		gotDec, err := d.ConvertValueForField(ctx, "Decimal { precision: 18, scale: 2 }", in)
		if err != nil {
			t.Fatalf("decimal %T err=%v", in, err)
		}
		if tv, ok := gotDec.(talon.Value); !ok || tv.Kind() != talon.KindDecimal {
			t.Fatalf("decimal %T=%#v", in, gotDec)
		}
	}

	// Zero *time.Time converts to nil (NULL) consistently across TIMESTAMP/DATE/TIME.
	zeroTime := time.Time{}
	if gotZero, err := d.ConvertValueForField(ctx, "Timestamp", &zeroTime); err != nil || gotZero != nil {
		t.Fatalf("zero *time.Time=%#v err=%v", gotZero, err)
	}

	// TIME column converts time.Time to talon.TimeValue and preserves sub-second in ConvertValueForLocal.
	tm := time.Date(2026, 12, 23, 15, 4, 5, 500_000_000, time.UTC)
	gotTm, err := d.ConvertValueForField(ctx, "Time", tm)
	if err != nil {
		t.Fatalf("TIME ConvertValueForField err=%v", err)
	}
	if tv, ok := gotTm.(talon.Value); !ok || tv.Kind() != talon.KindTime {
		t.Fatalf("TIME=%#v", gotTm)
	}
	localTm, err := d.ConvertValueForLocal(ctx, "Time", "15:04:05.5")
	if err != nil || localTm != "15:04:05.5" {
		t.Fatalf("TIME ConvertValueForLocal=%#v err=%v", localTm, err)
	}
}

func TestRound2HardeningLockClausesUpsertAndConnInvalidation(t *testing.T) {
	// Extended row lock clauses rejected both in DoFilter and nativeConn.QueryContext.
	fake := new(fakeNative)
	conn := &nativeConn{db: fake}
	for _, stmt := range []string{
		"SELECT id FROM users FOR NO KEY UPDATE",
		"SELECT id FROM users FOR KEY SHARE",
		"SELECT id FROM users FOR UPDATE",
	} {
		if _, err := conn.QueryContext(context.Background(), stmt, nil); err == nil {
			t.Fatalf("QueryContext accepted unsupported lock clause %q", stmt)
		}
	}

	// DML/DDL CodeResultIndeterminate must invalidate/close the native connection.
	dmlFake := &fakeNative{result: talon.SQLResult{}} // missing AffectedRows -> CodeResultIndeterminate
	dmlConn := &nativeConn{db: dmlFake}
	_, err := dmlConn.ExecContext(context.Background(), "UPDATE items SET x = 1 WHERE id = 1", nil)
	if talon.ErrorCodeOf(err) != talon.CodeResultIndeterminate || dmlConn.IsValid() || dmlFake.closed == 0 {
		t.Fatalf("DML indeterminate did not invalidate conn: err=%v valid=%v closed=%d", err, dmlConn.IsValid(), dmlFake.closed)
	}
	ddlFake := &fakeNative{queryError: &talon.TalonError{Code: talon.CodeProtocolViolation}}
	ddlConn := &nativeConn{db: ddlFake}
	_, err = ddlConn.ExecContext(context.Background(), "CREATE TABLE x (id INT PRIMARY KEY)", nil)
	if talon.ErrorCodeOf(err) != talon.CodeResultIndeterminate || ddlConn.IsValid() || ddlFake.closed == 0 {
		t.Fatalf("DDL indeterminate did not invalidate conn: err=%v valid=%v closed=%d", err, ddlConn.IsValid(), ddlFake.closed)
	}

	// FormatUpsert supports *gdb.Raw and gdb.Counter / *gdb.Counter.
	db, err := gdb.New(gdb.ConfigNode{Type: DriverName, Name: "/tmp/talon-goframe-r2-upsert"})
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{Core: db.GetCore()}
	rawNull := gdb.Raw("NULL")
	dec := &gdb.Counter{Field: "quota", Value: -2}
	upsert, err := d.FormatUpsert([]string{"id", "revoked_at", "attempts", "quota"}, nil, gdb.DoInsertOption{
		InsertOption: gdb.InsertOptionSave,
		OnConflict:   []string{"id"},
		OnDuplicateMap: map[string]any{
			"revoked_at": &rawNull,
			"attempts":   gdb.Counter{Field: "attempts", Value: 1},
			"quota":      dec,
		},
	})
	want := "ON CONFLICT (`id`) DO UPDATE SET `attempts`=`attempts`+1,`quota`=`quota`-2,`revoked_at`=NULL"
	if err != nil || upsert != want {
		t.Fatalf("upsert=%q err=%v, want %q", upsert, err, want)
	}

	// normalizeQueryArgs protects json.RawMessage and named []byte aliases from GoFrame slice expansion.
	type customBlob []byte
	norm, err := normalizeQueryArgs([]any{json.RawMessage(`{"x":1}`), json.RawMessage{}, customBlob("abc")})
	if err != nil || len(norm) != 3 {
		t.Fatalf("norm=%#v err=%v", norm, err)
	}
	if tv, ok := norm[0].(talon.Value); !ok || tv.Kind() != talon.KindJSON {
		t.Fatalf("arg0=%#v", norm[0])
	}
	if norm[1] != nil {
		t.Fatalf("empty json.RawMessage arg1=%#v, want nil", norm[1])
	}
	if b, ok := norm[2].([]byte); !ok || string(b) != "abc" {
		t.Fatalf("customBlob arg2=%#v", norm[2])
	}
}
