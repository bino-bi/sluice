// SPDX-License-Identifier: AGPL-3.0-or-later

package rest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/bino-bi/sluice/internal/queryservice"
	"github.com/bino-bi/sluice/pkg/apitypes"
)

// columnTypes returns one DuckDB type name per result column, as DuckDB's
// typeof() prints it. A column a post-query mask rewrites in Go to text is
// VARCHAR.
func columnTypes(res *queryservice.QueryResult) []string {
	out := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		out[i] = duckdbTypeName(c.SQLType)
		if textColumn(res, i) {
			out[i] = "VARCHAR"
		}
	}
	return out
}

// textColumn reports whether a post-query mask can turn the values of
// column i into text. jitter keeps the Go type of a number; fake, fpe,
// hash and unknown masks may return text.
func textColumn(res *queryservice.QueryResult, i int) bool {
	t, ok := res.PostMasked[i]
	return ok && t != apitypes.MaskJitter
}

// driverTypeNames maps the names the Go driver prints to the ones DuckDB
// prints, where they differ.
var driverTypeNames = map[string]string{
	"TIMESTAMPTZ": "TIMESTAMP WITH TIME ZONE",
	"TIMETZ":      "TIME WITH TIME ZONE",
	"SQLNULL":     "NULL",
}

// duckdbTypeName rewrites the driver's names in t, also inside nested
// types such as TIMESTAMPTZ[]. Quoted STRUCT field names stay as they are.
func duckdbTypeName(t string) string {
	var b strings.Builder
	for i := 0; i < len(t); {
		c := t[i]
		switch {
		case c == '"':
			j := i + 1
			for j < len(t) {
				if t[j] == '"' {
					if j+1 < len(t) && t[j+1] == '"' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			end := min(j+1, len(t))
			b.WriteString(t[i:end])
			i = end
		case isIdentByte(c):
			j := i
			for j < len(t) && isIdentByte(t[j]) {
				j++
			}
			word := t[i:j]
			if repl, ok := driverTypeNames[word]; ok {
				word = repl
			}
			b.WriteString(word)
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

// typedValue renders v as JSON null, a string or a number. colType is the
// column's DuckDB type name and tells DATE, TIME and TIMESTAMP apart, which
// all scan to time.Time. Integers of 64 bits and more are strings, so a
// client that reads JSON numbers as float64 keeps every digit.
func typedValue(v any, colType string) any {
	if colType == "JSON" && v != nil {
		// The driver decodes JSON, so a JSON scalar arrives as a Go string
		// or number. Encode it again to keep it JSON text.
		return jsonText(v)
	}
	switch x := v.(type) {
	case nil:
		return nil
	case bool:
		return strconv.FormatBool(x)
	case int8, int16, int32, uint8, uint16, uint32:
		return x
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case *big.Int:
		if x == nil {
			return nil
		}
		return x.String()
	case float32:
		return typedFloat(float64(x), x)
	case float64:
		return typedFloat(x, x)
	case duckdb.Decimal:
		return decimalText(x)
	case string:
		return x
	case time.Time:
		return timeText(x, colType)
	case []byte:
		if colType == "UUID" && len(x) == 16 {
			return uuidText(x)
		}
		return base64.StdEncoding.EncodeToString(x)
	case duckdb.Interval:
		return intervalText(x)
	default:
		// LIST, ARRAY, STRUCT, MAP and UNION: the value as JSON text.
		return jsonText(v)
	}
}

func jsonText(v any) string {
	b, err := json.Marshal(nestedValue(v))
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// typedText is typedValue for a column whose values must all be text.
func typedText(v any, colType string) any {
	out := typedValue(v, colType)
	if out == nil {
		return nil
	}
	if s, ok := out.(string); ok {
		return s
	}
	b, err := json.Marshal(out)
	if err != nil {
		return fmt.Sprintf("%v", out)
	}
	return string(b)
}

// typedFloat keeps a finite float as a number. NaN and the infinities
// have no JSON number, so they become the text DuckDB casts back.
func typedFloat(f float64, orig any) any {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return orig
}

// decimalText prints d with exactly Scale digits after the point, as
// DuckDB does: 12.50 stays 12.50.
func decimalText(d duckdb.Decimal) string {
	if d.Value == nil {
		return "0"
	}
	digits := new(big.Int).Abs(d.Value).String()
	scale := int(d.Scale)
	sign := ""
	if d.Value.Sign() < 0 {
		sign = "-"
	}
	if scale == 0 {
		return sign + digits
	}
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale-len(digits)+1) + digits
	}
	cut := len(digits) - scale
	return sign + digits[:cut] + "." + digits[cut:]
}

// timeText prints a DATE as YYYY-MM-DD, a TIME as hh:mm:ss[.fraction],
// a TIME WITH TIME ZONE with its offset, and every timestamp as RFC 3339
// in UTC.
func timeText(t time.Time, colType string) string {
	if s, ok := infinityText(t, colType); ok {
		return s
	}
	switch colType {
	case "DATE":
		return t.Format(time.DateOnly)
	case "TIME":
		return t.Format("15:04:05.999999999")
	case "TIME WITH TIME ZONE":
		return t.Format("15:04:05.999999999Z07:00")
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// infinityText detects DuckDB's infinite DATE and TIMESTAMP values. The
// driver scans them to far-off finite times that DuckDB cannot cast back,
// so they are written as "infinity" and "-infinity", which it can.
func infinityText(t time.Time, colType string) (string, bool) {
	var v, limit int64
	switch colType {
	case "DATE":
		v, limit = t.Unix(), math.MaxInt32*86400
	case "TIMESTAMP", "TIMESTAMP WITH TIME ZONE":
		v, limit = t.UnixMicro(), math.MaxInt64
	case "TIMESTAMP_NS":
		v, limit = t.UnixNano(), math.MaxInt64
	default:
		return "", false
	}
	switch v {
	case limit:
		return "infinity", true
	case -limit:
		return "-infinity", true
	}
	return "", false
}

func uuidText(b []byte) string {
	const hex = "0123456789abcdef"
	out := make([]byte, 0, 36)
	for i, c := range b {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out = append(out, '-')
		}
		out = append(out, hex[c>>4], hex[c&0x0f])
	}
	return string(out)
}

// intervalText prints an INTERVAL in a form DuckDB casts back without
// loss, such as "1 months 2 days 3500000 microseconds".
func intervalText(iv duckdb.Interval) string {
	return fmt.Sprintf("%d months %d days %d microseconds", iv.Months, iv.Days, iv.Micros)
}

// nestedValue prepares a LIST, STRUCT, MAP or UNION value for JSON text.
// Inside JSON text a 64-bit integer keeps its digits, so numbers stay
// numbers; DECIMAL keeps its scale as a JSON number.
func nestedValue(v any) any {
	switch x := v.(type) {
	case nil, bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return x
	case float32:
		return typedFloat(float64(x), x)
	case float64:
		return typedFloat(x, x)
	case *big.Int:
		if x == nil {
			return nil
		}
		return json.Number(x.String())
	case duckdb.Decimal:
		return json.Number(decimalText(x))
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	case duckdb.Interval:
		return intervalText(x)
	case duckdb.Union:
		return nestedValue(x.Value)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = nestedValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = nestedValue(e)
		}
		return out
	case duckdb.OrderedMap:
		var out duckdb.OrderedMap
		keys, vals := x.Keys(), x.Values()
		for i := range keys {
			out.Set(keys[i], nestedValue(vals[i]))
		}
		return out
	default:
		return v
	}
}

// asciiJSON encodes v as JSON with every non-ASCII rune escaped, so the
// result is safe as an HTTP header value.
func asciiJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		b = b[size:]
		switch {
		case r < utf8.RuneSelf:
			sb.WriteRune(r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(&sb, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			fmt.Fprintf(&sb, `\u%04x`, r)
		}
	}
	return sb.String(), nil
}
