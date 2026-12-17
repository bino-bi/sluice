// SPDX-License-Identifier: AGPL-3.0-or-later

package common

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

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
func IntrospectTables(ctx context.Context, conn *sql.Conn, catalog, list string) (pkgds.Schema, error) {
	rows, err := conn.QueryContext(ctx, list)
	if err != nil {
		return pkgds.Schema{}, fmt.Errorf("list tables of %q: %w", catalog, err)
	}
	type name struct{ schema, table string }
	var tables []name
	for rows.Next() {
		var n name
		if err := rows.Scan(&n.schema, &n.table); err != nil {
			_ = rows.Close()
			return pkgds.Schema{}, fmt.Errorf("list tables of %q: scan: %w", catalog, err)
		}
		tables = append(tables, n)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return pkgds.Schema{}, fmt.Errorf("list tables of %q: rows: %w", catalog, err)
	}
	// Byte order, as DuckDB's ORDER BY on information_schema.
	sort.Slice(tables, func(i, j int) bool {
		if tables[i].schema != tables[j].schema {
			return tables[i].schema < tables[j].schema
		}
		return tables[i].table < tables[j].table
	})

	sch := pkgds.Schema{Catalog: catalog}
	for i, t := range tables {
		if i == 0 || t.schema != tables[i-1].schema {
			sch.Schemas = append(sch.Schemas, pkgds.SchemaNS{Name: t.schema})
		}
		cols, err := TableColumns(ctx, conn, catalog, t.schema, t.table)
		if err != nil {
			return pkgds.Schema{}, err
		}
		ns := &sch.Schemas[len(sch.Schemas)-1]
		ns.Tables = append(ns.Tables, pkgds.Table{Name: t.table, Columns: cols})
	}
	return sch, nil
}

// TableColumns returns the columns of one table in column order through
// pragma_table_info. The table name is fully qualified, so DuckDB binds
// it in catalog alone.
func TableColumns(ctx context.Context, conn *sql.Conn, catalog, schema, table string) ([]pkgds.Column, error) {
	qualified := QuoteIdent(catalog) + "." + QuoteIdent(schema) + "." + QuoteIdent(table)
	q := `SELECT cid, name, type, "notnull" FROM pragma_table_info('` + EscapeSQLString(qualified) + `') ORDER BY cid`
	rows, err := conn.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", qualified, err)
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
			return nil, fmt.Errorf("columns of %s: scan: %w", qualified, err)
		}
		c.Nullable = !notNull
		c.Position = cid + 1
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("columns of %s: rows: %w", qualified, err)
	}
	return cols, nil
}
