// SPDX-License-Identifier: AGPL-3.0-or-later

package rest

import (
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/bino-bi/sluice/internal/executor"
	"github.com/bino-bi/sluice/internal/queryservice"
	"github.com/bino-bi/sluice/pkg/apitypes"
)

func TestDuckdbTypeName(t *testing.T) {
	for in, want := range map[string]string{
		"TIMESTAMPTZ":                       "TIMESTAMP WITH TIME ZONE",
		"TIMETZ[]":                          "TIME WITH TIME ZONE[]",
		"MAP(VARCHAR, TIMESTAMPTZ)":         "MAP(VARCHAR, TIMESTAMP WITH TIME ZONE)",
		`STRUCT("TIMETZ" TIMETZ)`:           `STRUCT("TIMETZ" TIME WITH TIME ZONE)`,
		`STRUCT("a""TIMETZ" INTEGER)`:       `STRUCT("a""TIMETZ" INTEGER)`,
		"SQLNULL":                           "NULL",
		"DECIMAL(18,2)":                     "DECIMAL(18,2)",
		"TIMESTAMP_NS":                      "TIMESTAMP_NS",
		"STRUCT(\"a\" INTEGER, \"b\" BLOB)": "STRUCT(\"a\" INTEGER, \"b\" BLOB)",
	} {
		if got := duckdbTypeName(in); got != want {
			t.Errorf("duckdbTypeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTypedValue(t *testing.T) {
	huge, _ := new(big.Int).SetString("170141183460469231731687303715884105727", 10)
	ts := time.Date(2024, 1, 2, 3, 4, 5, 500000000, time.UTC)
	for _, tc := range []struct {
		v       any
		colType string
		want    any
	}{
		{nil, "INTEGER", nil},
		{int32(7), "INTEGER", int32(7)},
		{int64(9007199254740993), "BIGINT", "9007199254740993"},
		{uint64(math.MaxUint64), "UBIGINT", "18446744073709551615"},
		{huge, "HUGEINT", "170141183460469231731687303715884105727"},
		{1.5, "DOUBLE", 1.5},
		{math.NaN(), "DOUBLE", "NaN"},
		{math.Inf(-1), "DOUBLE", "-Infinity"},
		{duckdb.Decimal{Width: 18, Scale: 2, Value: big.NewInt(-5)}, "DECIMAL(18,2)", "-0.05"},
		{duckdb.Decimal{Width: 18, Scale: 2, Value: big.NewInt(1200)}, "DECIMAL(18,2)", "12.00"},
		{duckdb.Decimal{Width: 4, Scale: 0, Value: big.NewInt(12)}, "DECIMAL(4,0)", "12"},
		{false, "BOOLEAN", "false"},
		{ts, "DATE", "2024-01-02"},
		{ts, "TIME", "03:04:05.5"},
		{time.Date(0, 1, 1, 3, 4, 5, 0, time.FixedZone("", 7200)), "TIME WITH TIME ZONE", "03:04:05+02:00"},
		{ts.In(time.FixedZone("", 3600)), "TIMESTAMP WITH TIME ZONE", "2024-01-02T03:04:05.5Z"},
		{[]byte{0, 255}, "BLOB", "AP8="},
		{[]byte{0xfc, 0x51, 0x36, 0xea, 0xdd, 0xa9, 0x49, 0xb4, 0xbe, 0xb6, 0xed, 0xd0, 0xd8, 0xc7, 0xac, 0xb4}, "UUID", "fc5136ea-dda9-49b4-beb6-edd0d8c7acb4"},
		{duckdb.Interval{Months: 1, Days: 2, Micros: 3500000}, "INTERVAL", "1 months 2 days 3500000 microseconds"},
		{[]any{int64(9007199254740993), nil}, "BIGINT[]", "[9007199254740993,null]"},
		{"abc", "JSON", `"abc"`},
		{float64(5), "JSON", "5"},
		{map[string]any{"a": duckdb.Decimal{Scale: 1, Value: big.NewInt(15)}}, "STRUCT(a DECIMAL(2,1))", `{"a":1.5}`},
	} {
		if got := typedValue(tc.v, tc.colType); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("typedValue(%#v, %q) = %#v, want %#v", tc.v, tc.colType, got, tc.want)
		}
	}
}

// A post-query mask such as fake can return text for a number column, so
// such a column is VARCHAR and its values are text. jitter keeps the type.
func TestColumnTypes_PostMaskedIsText(t *testing.T) {
	res := &queryservice.QueryResult{
		Columns: []executor.ColumnInfo{
			{Name: "id", SQLType: "INTEGER"}, {Name: "total", SQLType: "INTEGER"}, {Name: "amount", SQLType: "DECIMAL(10,2)"},
		},
		PostMasked: map[int]apitypes.MaskType{1: apitypes.MaskFake, 2: apitypes.MaskJitter},
	}
	if got, want := columnTypes(res), []string{"INTEGER", "VARCHAR", "DECIMAL(10,2)"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("columnTypes = %q, want %q", got, want)
	}
	if got := typedText(int32(42), "VARCHAR"); got != "42" {
		t.Fatalf("typedText = %#v, want \"42\"", got)
	}
}

func TestASCIIJSON(t *testing.T) {
	got, err := asciiJSON([]string{`STRUCT("ä😀" INTEGER)`})
	if err != nil {
		t.Fatal(err)
	}
	if want := `["STRUCT(\"\u00e4\ud83d\ude00\" INTEGER)"]`; got != want {
		t.Fatalf("asciiJSON = %s, want %s", got, want)
	}
}
