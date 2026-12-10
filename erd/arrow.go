package erd

// Arrow codec for schema state captures. A capture stores the ERD model as
// two Apache Arrow IPC streams: one for tables (with nested columns and
// indexes), one for foreign keys. Groups are never persisted (ApplyGroups).

import (
	"bytes"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// captureSchemaNameKey is the Arrow schema-metadata key on the tables stream
// carrying the Postgres schema name, so decode can rebuild ERD.Schema without
// consulting the meta row.
const captureSchemaNameKey = "dbmgr.schema_name"

// legacyCaptureSchemaNameKey is the key captures were written under before
// extraction; stored payloads still carry it and are never rewritten.
const legacyCaptureSchemaNameKey = "armornet.schema_name"

var captureColumnStruct = arrow.StructOf(
	arrow.Field{Name: "name", Type: arrow.BinaryTypes.String},
	arrow.Field{Name: "type", Type: arrow.BinaryTypes.String},
	arrow.Field{Name: "pk", Type: arrow.FixedWidthTypes.Boolean},
	arrow.Field{Name: "fk", Type: arrow.BinaryTypes.String, Nullable: true},
	arrow.Field{Name: "unique", Type: arrow.FixedWidthTypes.Boolean},
	arrow.Field{Name: "nullable", Type: arrow.FixedWidthTypes.Boolean},
	arrow.Field{Name: "default", Type: arrow.BinaryTypes.String, Nullable: true},
)

var captureIndexStruct = arrow.StructOf(
	arrow.Field{Name: "name", Type: arrow.BinaryTypes.String},
	arrow.Field{Name: "unique", Type: arrow.FixedWidthTypes.Boolean},
	arrow.Field{Name: "method", Type: arrow.BinaryTypes.String},
	arrow.Field{Name: "columns", Type: arrow.BinaryTypes.String},
)

var captureCheckStruct = arrow.StructOf(
	arrow.Field{Name: "name", Type: arrow.BinaryTypes.String},
	arrow.Field{Name: "expression", Type: arrow.BinaryTypes.String},
)

func captureTablesSchema(schemaName string) *arrow.Schema {
	md := arrow.NewMetadata([]string{captureSchemaNameKey}, []string{schemaName})
	return arrow.NewSchema([]arrow.Field{
		{Name: "name", Type: arrow.BinaryTypes.String},
		{Name: "approx_rows", Type: arrow.PrimitiveTypes.Int64},
		{Name: "primary_key", Type: arrow.ListOf(arrow.BinaryTypes.String)},
		{Name: "columns", Type: arrow.ListOf(captureColumnStruct)},
		{Name: "indexes", Type: arrow.ListOf(captureIndexStruct)},
		{Name: "checks", Type: arrow.ListOf(captureCheckStruct)},
	}, &md)
}

func captureFKsSchema() *arrow.Schema {
	return arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.BinaryTypes.String},
		{Name: "from_table", Type: arrow.BinaryTypes.String},
		{Name: "from_columns", Type: arrow.ListOf(arrow.BinaryTypes.String)},
		{Name: "to_table", Type: arrow.BinaryTypes.String},
		{Name: "to_columns", Type: arrow.ListOf(arrow.BinaryTypes.String)},
		{Name: "on_delete", Type: arrow.BinaryTypes.String},
	}, nil)
}

// encodeERDArrow serializes an ERD into two Arrow IPC streams: a tables
// stream (one row per table) and a foreign-keys stream (one row per FK).
// Output is deterministic for the same input.
func encodeERDArrow(e *ERD) (tablesIPC, fksIPC []byte, err error) {
	if e == nil {
		return nil, nil, fmt.Errorf("encodeERDArrow: nil ERD")
	}
	tablesIPC, err = encodeCaptureTables(e)
	if err != nil {
		return nil, nil, fmt.Errorf("encodeERDArrow: tables: %w", err)
	}
	fksIPC, err = encodeCaptureFKs(e.ForeignKeys)
	if err != nil {
		return nil, nil, fmt.Errorf("encodeERDArrow: foreign keys: %w", err)
	}
	return tablesIPC, fksIPC, nil
}

func encodeCaptureTables(e *ERD) ([]byte, error) {
	schema := captureTablesSchema(e.Schema)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()

	nameB := rb.Field(0).(*array.StringBuilder)
	rowsB := rb.Field(1).(*array.Int64Builder)
	pkB := rb.Field(2).(*array.ListBuilder)
	pkItemB := pkB.ValueBuilder().(*array.StringBuilder)
	colsB := rb.Field(3).(*array.ListBuilder)
	colB := colsB.ValueBuilder().(*array.StructBuilder)
	colNameB := colB.FieldBuilder(0).(*array.StringBuilder)
	colTypeB := colB.FieldBuilder(1).(*array.StringBuilder)
	colPKB := colB.FieldBuilder(2).(*array.BooleanBuilder)
	colFKB := colB.FieldBuilder(3).(*array.StringBuilder)
	colUniqueB := colB.FieldBuilder(4).(*array.BooleanBuilder)
	colNullableB := colB.FieldBuilder(5).(*array.BooleanBuilder)
	colDefaultB := colB.FieldBuilder(6).(*array.StringBuilder)
	idxsB := rb.Field(4).(*array.ListBuilder)
	idxB := idxsB.ValueBuilder().(*array.StructBuilder)
	idxNameB := idxB.FieldBuilder(0).(*array.StringBuilder)
	idxUniqueB := idxB.FieldBuilder(1).(*array.BooleanBuilder)
	idxMethodB := idxB.FieldBuilder(2).(*array.StringBuilder)
	idxColumnsB := idxB.FieldBuilder(3).(*array.StringBuilder)
	chksB := rb.Field(5).(*array.ListBuilder)
	chkB := chksB.ValueBuilder().(*array.StructBuilder)
	chkNameB := chkB.FieldBuilder(0).(*array.StringBuilder)
	chkExprB := chkB.FieldBuilder(1).(*array.StringBuilder)

	for _, t := range e.Tables {
		nameB.Append(t.Name)
		rowsB.Append(t.ApproxRows)

		pkB.Append(true)
		for _, c := range t.PrimaryKey {
			pkItemB.Append(c)
		}

		colsB.Append(true)
		for _, c := range t.Columns {
			colB.Append(true)
			colNameB.Append(c.Name)
			colTypeB.Append(c.Type)
			colPKB.Append(c.PK)
			if c.FK != nil {
				colFKB.Append(*c.FK)
			} else {
				colFKB.AppendNull()
			}
			colUniqueB.Append(c.Unique)
			colNullableB.Append(c.Nullable)
			if c.Default != nil {
				colDefaultB.Append(*c.Default)
			} else {
				colDefaultB.AppendNull()
			}
		}

		idxsB.Append(true)
		for _, ix := range t.Indexes {
			idxB.Append(true)
			idxNameB.Append(ix.Name)
			idxUniqueB.Append(ix.Unique)
			idxMethodB.Append(ix.Method)
			idxColumnsB.Append(ix.storedColumns())
		}

		chksB.Append(true)
		for _, ck := range t.Checks {
			chkB.Append(true)
			chkNameB.Append(ck.Name)
			chkExprB.Append(ck.Expression)
		}
	}

	return captureWriteIPC(schema, rb)
}

func encodeCaptureFKs(fks []ForeignKey) ([]byte, error) {
	schema := captureFKsSchema()
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()

	idB := rb.Field(0).(*array.StringBuilder)
	fromTableB := rb.Field(1).(*array.StringBuilder)
	fromColsB := rb.Field(2).(*array.ListBuilder)
	fromColItemB := fromColsB.ValueBuilder().(*array.StringBuilder)
	toTableB := rb.Field(3).(*array.StringBuilder)
	toColsB := rb.Field(4).(*array.ListBuilder)
	toColItemB := toColsB.ValueBuilder().(*array.StringBuilder)
	onDeleteB := rb.Field(5).(*array.StringBuilder)

	for _, fk := range fks {
		idB.Append(fk.ID)
		fromTableB.Append(fk.FromTable)
		fromColsB.Append(true)
		for _, c := range fk.FromColumns {
			fromColItemB.Append(c)
		}
		toTableB.Append(fk.ToTable)
		toColsB.Append(true)
		for _, c := range fk.ToColumns {
			toColItemB.Append(c)
		}
		onDeleteB.Append(fk.OnDelete)
	}

	return captureWriteIPC(schema, rb)
}

// captureWriteIPC flushes a record builder into a single-batch Arrow IPC
// stream.
func captureWriteIPC(schema *arrow.Schema, rb *array.RecordBuilder) ([]byte, error) {
	rec := rb.NewRecordBatch()
	defer rec.Release()

	var buf bytes.Buffer
	w := ipc.NewWriter(&buf, ipc.WithSchema(schema), ipc.WithAllocator(memory.DefaultAllocator))
	if err := w.Write(rec); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeERDArrow rebuilds an ungrouped ERD from its two IPC streams.
func decodeERDArrow(tablesIPC, fksIPC []byte) (*ERD, error) {
	out := &ERD{Groups: map[string]Group{}}

	if err := captureReadIPC(tablesIPC, func(schema *arrow.Schema, rec arrow.RecordBatch) error {
		if v, ok := schema.Metadata().GetValue(captureSchemaNameKey); ok {
			out.Schema = v
		} else if v, ok := schema.Metadata().GetValue(legacyCaptureSchemaNameKey); ok {
			out.Schema = v
		}
		return decodeCaptureTables(rec, out)
	}); err != nil {
		return nil, fmt.Errorf("decodeERDArrow: tables: %w", err)
	}

	if err := captureReadIPC(fksIPC, func(_ *arrow.Schema, rec arrow.RecordBatch) error {
		return decodeCaptureFKs(rec, out)
	}); err != nil {
		return nil, fmt.Errorf("decodeERDArrow: foreign keys: %w", err)
	}
	return out, nil
}

// captureReadIPC opens an IPC stream and invokes fn for every record batch.
func captureReadIPC(data []byte, fn func(*arrow.Schema, arrow.RecordBatch) error) error {
	r, err := ipc.NewReader(bytes.NewReader(data), ipc.WithAllocator(memory.DefaultAllocator))
	if err != nil {
		return err
	}
	defer r.Release()
	for r.Next() {
		if err := fn(r.Schema(), r.RecordBatch()); err != nil {
			return err
		}
	}
	return r.Err()
}

func decodeCaptureTables(rec arrow.RecordBatch, out *ERD) error {
	// 5 columns = a stream written before CHECK constraints were captured;
	// those decode with empty Checks rather than failing.
	if rec.NumCols() != 5 && rec.NumCols() != 6 {
		return fmt.Errorf("tables record has %d columns, want 5 or 6", rec.NumCols())
	}
	nameA, ok := rec.Column(0).(*array.String)
	if !ok {
		return fmt.Errorf("column name is %T, want utf8", rec.Column(0))
	}
	rowsA, ok := rec.Column(1).(*array.Int64)
	if !ok {
		return fmt.Errorf("column approx_rows is %T, want int64", rec.Column(1))
	}
	pkA, ok := rec.Column(2).(*array.List)
	if !ok {
		return fmt.Errorf("column primary_key is %T, want list", rec.Column(2))
	}
	pkItems := pkA.ListValues().(*array.String)
	colsA, ok := rec.Column(3).(*array.List)
	if !ok {
		return fmt.Errorf("column columns is %T, want list", rec.Column(3))
	}
	colStruct := colsA.ListValues().(*array.Struct)
	colName := colStruct.Field(0).(*array.String)
	colType := colStruct.Field(1).(*array.String)
	colPK := colStruct.Field(2).(*array.Boolean)
	colFK := colStruct.Field(3).(*array.String)
	colUnique := colStruct.Field(4).(*array.Boolean)
	colNullable := colStruct.Field(5).(*array.Boolean)
	colDefault := colStruct.Field(6).(*array.String)
	idxsA, ok := rec.Column(4).(*array.List)
	if !ok {
		return fmt.Errorf("column indexes is %T, want list", rec.Column(4))
	}
	idxStruct := idxsA.ListValues().(*array.Struct)
	idxName := idxStruct.Field(0).(*array.String)
	idxUnique := idxStruct.Field(1).(*array.Boolean)
	idxMethod := idxStruct.Field(2).(*array.String)
	idxColumns := idxStruct.Field(3).(*array.String)

	var chksA *array.List
	var chkName, chkExpr *array.String
	if rec.NumCols() == 6 {
		var ok bool
		chksA, ok = rec.Column(5).(*array.List)
		if !ok {
			return fmt.Errorf("column checks is %T, want list", rec.Column(5))
		}
		chkStruct := chksA.ListValues().(*array.Struct)
		chkName = chkStruct.Field(0).(*array.String)
		chkExpr = chkStruct.Field(1).(*array.String)
	}

	for i := 0; i < int(rec.NumRows()); i++ {
		t := Table{
			Name:       nameA.Value(i),
			ApproxRows: rowsA.Value(i),
			PrimaryKey: []string{},
			Indexes:    []Index{},
			Checks:     []Check{},
		}

		ps, pe := pkA.ValueOffsets(i)
		for j := ps; j < pe; j++ {
			t.PrimaryKey = append(t.PrimaryKey, pkItems.Value(int(j)))
		}

		cs, ce := colsA.ValueOffsets(i)
		for j := int(cs); j < int(ce); j++ {
			c := Column{
				Name:     colName.Value(j),
				Type:     colType.Value(j),
				PK:       colPK.Value(j),
				Unique:   colUnique.Value(j),
				Nullable: colNullable.Value(j),
			}
			if colFK.IsValid(j) {
				v := colFK.Value(j)
				c.FK = &v
			}
			if colDefault.IsValid(j) {
				v := colDefault.Value(j)
				c.Default = &v
			}
			t.Columns = append(t.Columns, c)
		}

		is, ie := idxsA.ValueOffsets(i)
		for j := int(is); j < int(ie); j++ {
			ix := Index{Name: idxName.Value(j), Unique: idxUnique.Value(j)}
			ix.Method, ix.Columns, ix.Where = parseIndexDef(" USING " + idxMethod.Value(j) + " (" + idxColumns.Value(j) + ")")
			t.Indexes = append(t.Indexes, ix)
		}

		if chksA != nil {
			ks, ke := chksA.ValueOffsets(i)
			for j := int(ks); j < int(ke); j++ {
				t.Checks = append(t.Checks, Check{
					Name:       chkName.Value(j),
					Expression: chkExpr.Value(j),
				})
			}
		}

		out.Tables = append(out.Tables, t)
	}
	return nil
}

func decodeCaptureFKs(rec arrow.RecordBatch, out *ERD) error {
	if rec.NumCols() != 6 {
		return fmt.Errorf("foreign-keys record has %d columns, want 6", rec.NumCols())
	}
	idA := rec.Column(0).(*array.String)
	fromTableA := rec.Column(1).(*array.String)
	fromColsA, ok := rec.Column(2).(*array.List)
	if !ok {
		return fmt.Errorf("column from_columns is %T, want list", rec.Column(2))
	}
	fromItems := fromColsA.ListValues().(*array.String)
	toTableA := rec.Column(3).(*array.String)
	toColsA, ok := rec.Column(4).(*array.List)
	if !ok {
		return fmt.Errorf("column to_columns is %T, want list", rec.Column(4))
	}
	toItems := toColsA.ListValues().(*array.String)
	onDeleteA := rec.Column(5).(*array.String)

	for i := 0; i < int(rec.NumRows()); i++ {
		fk := ForeignKey{
			ID:        idA.Value(i),
			FromTable: fromTableA.Value(i),
			ToTable:   toTableA.Value(i),
			OnDelete:  onDeleteA.Value(i),
		}
		fs, fe := fromColsA.ValueOffsets(i)
		for j := fs; j < fe; j++ {
			fk.FromColumns = append(fk.FromColumns, fromItems.Value(int(j)))
		}
		ts, te := toColsA.ValueOffsets(i)
		for j := ts; j < te; j++ {
			fk.ToColumns = append(fk.ToColumns, toItems.Value(int(j)))
		}
		out.ForeignKeys = append(out.ForeignKeys, fk)
	}
	return nil
}
