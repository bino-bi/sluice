// SPDX-License-Identifier: AGPL-3.0-or-later

package common

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	duckdb "github.com/duckdb/duckdb-go/v2"

	pkgds "github.com/bino-bi/sluice/pkg/datasource"
)

// IntrospectCatalog walks information_schema.columns for the given
// attached catalog and assembles the pkgds.Schema shape shared by the
// view-based drivers (s3, http).
func IntrospectCatalog(ctx context.Context, conn *sql.Conn, catalog string) (pkgds.Schema, error) {
	const q = `
SELECT table_schema, table_name, column_name, data_type, is_nullable, ordinal_position
FROM information_schema.columns
WHERE table_catalog = ?
ORDER BY table_schema, table_name, ordinal_position
`
	rows, err := conn.QueryContext(ctx, q, catalog)
	if err != nil {
		return pkgds.Schema{}, fmt.Errorf("introspect %q: %w", catalog, err)
	}
	defer func() { _ = rows.Close() }()

	sch := pkgds.Schema{Catalog: catalog}
	byNS := map[string]*pkgds.SchemaNS{}
	byTable := map[string]*pkgds.Table{}
	for rows.Next() {
		var (
			nsName, tblName, colName, dataType, isNullable string
			ordinal                                        int32
		)
		if err := rows.Scan(&nsName, &tblName, &colName, &dataType, &isNullable, &ordinal); err != nil {
			return pkgds.Schema{}, fmt.Errorf("introspect %q: scan: %w", catalog, err)
		}
		ns := byNS[nsName]
		if ns == nil {
			sch.Schemas = append(sch.Schemas, pkgds.SchemaNS{Name: nsName})
			ns = &sch.Schemas[len(sch.Schemas)-1]
			byNS[nsName] = ns
		}
		key := nsName + "." + tblName
		tbl := byTable[key]
		if tbl == nil {
			ns.Tables = append(ns.Tables, pkgds.Table{Name: tblName})
			tbl = &ns.Tables[len(ns.Tables)-1]
			byTable[key] = tbl
		}
		tbl.Columns = append(tbl.Columns, pkgds.Column{
			Name:     colName,
			SQLType:  dataType,
			Nullable: strings.EqualFold(isNullable, "YES"),
			Position: ordinal,
		})
	}
	if err := rows.Err(); err != nil {
		return pkgds.Schema{}, fmt.Errorf("introspect %q: rows: %w", catalog, err)
	}
	return sch, nil
}

// IntrospectTables builds the schema of catalog from pragma_table_info,
// one call per table. list is a query that returns (schema, table) rows
// and must read only catalog, such as postgres_query on it. Unlike
// information_schema, which reads every attached catalog, this fails only
// when catalog itself fails. Tables, columns and types come out as
// IntrospectCatalog reports them.
//
// The calls share one prepared statement in one transaction: in
// autocommit mode each call reads the catalog's table list again, which
// makes the load quadratic for sqlite and costs remote round trips for
// postgres. A table that the source lists but DuckDB does not know, such
// as one in a schema created after DuckDB cached the schema list, is left
// out, as information_schema leaves it out.
func IntrospectTables(ctx context.Context, conn *sql.Conn, catalog, list string) (pkgds.Schema, error) {
	tables, err := listTables(ctx, conn, catalog, list)
	if err != nil {
		return pkgds.Schema{}, err
	}
	sch := pkgds.Schema{Catalog: catalog}
	r := &columnReader{conn: conn}
	defer r.close()
	for _, t := range tables {
		cols, err := r.columns(ctx, catalog, t.schema, t.table)
		if isUnknownRelation(err) {
			slog.WarnContext(ctx, "schema: relation listed by the source is unknown to DuckDB, left out",
				slog.String("catalog", catalog),
				slog.String("schema", t.schema),
				slog.String("table", t.table),
				slog.String("error", firstLine(err.Error())),
			)
			continue
		}
		if err != nil {
			return pkgds.Schema{}, err
		}
		if len(sch.Schemas) == 0 || t.schema != sch.Schemas[len(sch.Schemas)-1].Name {
			sch.Schemas = append(sch.Schemas, pkgds.SchemaNS{Name: t.schema})
		}
		ns := &sch.Schemas[len(sch.Schemas)-1]
		ns.Tables = append(ns.Tables, pkgds.Table{Name: t.table, Columns: cols})
	}
	if err := r.commit(); err != nil {
		return pkgds.Schema{}, fmt.Errorf("columns of %q: %w", catalog, err)
	}
	return sch, nil
}

type tableName struct{ schema, table string }

// listTables runs list and returns its rows in byte order, as DuckDB's
// ORDER BY on information_schema.
func listTables(ctx context.Context, conn *sql.Conn, catalog, list string) ([]tableName, error) {
	rows, err := conn.QueryContext(ctx, list)
	if err != nil {
		return nil, fmt.Errorf("list tables of %q: %w", catalog, err)
	}
	defer func() { _ = rows.Close() }()
	var tables []tableName
	for rows.Next() {
		var n tableName
		if err := rows.Scan(&n.schema, &n.table); err != nil {
			return nil, fmt.Errorf("list tables of %q: scan: %w", catalog, err)
		}
		tables = append(tables, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tables of %q: rows: %w", catalog, err)
	}
	sort.Slice(tables, func(i, j int) bool {
		if tables[i].schema != tables[j].schema {
			return tables[i].schema < tables[j].schema
		}
		return tables[i].table < tables[j].table
	})
	return tables, nil
}

// isUnknownRelation reports whether err is DuckDB's catalog error for a
// table or schema it does not know. The list query has already read the
// catalog, so the catalog itself exists.
func isUnknownRelation(err error) bool {
	var de *duckdb.Error
	return errors.As(err, &de) && de.Type == duckdb.ErrorTypeCatalog &&
		strings.Contains(de.Msg, "does not exist")
}

// columnReader reads table columns with one prepared statement inside one
// transaction on conn. A failed statement aborts the transaction, so the
// next read starts a new one.
type columnReader struct {
	conn *sql.Conn
	stmt *sql.Stmt
}

// No ORDER BY: in SQL it costs about a sixth of the load. scanColumns
// sorts by position instead.
const tableInfoQuery = `SELECT cid, name, type, "notnull" FROM pragma_table_info(?)`

func (r *columnReader) begin(ctx context.Context) error {
	if _, err := r.conn.ExecContext(ctx, "BEGIN TRANSACTION"); err != nil {
		return err
	}
	stmt, err := r.conn.PrepareContext(ctx, tableInfoQuery)
	if err != nil {
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		return err
	}
	r.stmt = stmt
	return nil
}

// end closes the statement and ends the transaction with verb.
func (r *columnReader) end(ctx context.Context, verb string) error {
	if r.stmt == nil {
		return nil
	}
	_ = r.stmt.Close()
	r.stmt = nil
	_, err := r.conn.ExecContext(ctx, verb)
	return err
}

func (r *columnReader) commit() error { return r.end(context.Background(), "COMMIT") }

func (r *columnReader) close() { _ = r.end(context.Background(), "ROLLBACK") }

func (r *columnReader) columns(ctx context.Context, catalog, schema, table string) ([]pkgds.Column, error) {
	qualified := QuoteIdent(catalog) + "." + QuoteIdent(schema) + "." + QuoteIdent(table)
	if r.stmt == nil {
		if err := r.begin(ctx); err != nil {
			return nil, fmt.Errorf("columns of %s: %w", qualified, err)
		}
	}
	cols, err := scanColumns(r.stmt.QueryContext(ctx, qualified))
	if err != nil {
		_ = r.end(context.WithoutCancel(ctx), "ROLLBACK")
		return nil, fmt.Errorf("columns of %s: %w", qualified, err)
	}
	return cols, nil
}

func scanColumns(rows *sql.Rows, err error) ([]pkgds.Column, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cols []pkgds.Column
	for rows.Next() {
		var (
			cid     int32
			c       pkgds.Column
			notNull bool
		)
		if err := rows.Scan(&cid, &c.Name, &c.SQLType, &notNull); err != nil {
			return nil, err
		}
		c.Nullable = !notNull
		c.Position = cid + 1
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(cols, func(i, j int) bool { return cols[i].Position < cols[j].Position })
	return cols, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
