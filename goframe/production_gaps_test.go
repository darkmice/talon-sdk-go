package goframe

import (
	"context"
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
