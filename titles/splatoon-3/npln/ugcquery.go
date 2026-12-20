package npln

// ugcquery — Firestore-shaped StructuredQuery evaluation and field-mask projection for Splatoon 3's
// ugcstore (collections, all_descendants, filters, ordering, cursors, offset, limit, projection).

import (
	"bytes"
	"math"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	commonpb "github.com/openpak/npln/proto/common"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

const ugcMaxQueryResults = 300

func splitFieldPath(p string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, r := range p {
		switch {
		case r == '`':
			quoted = !quoted
		case r == '.' && !quoted:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	return append(out, cur.String())
}

func lookupFieldQ(m *commonpb.MapValue, path string) *commonpb.Value {
	segs := splitFieldPath(path)
	for i, s := range segs {
		v := m.GetFields()[s]
		if v == nil || i == len(segs)-1 {
			return v
		}
		m = v.GetMapValue()
	}
	return nil
}

func setFieldQ(m *commonpb.MapValue, path string, v *commonpb.Value) {
	segs := splitFieldPath(path)
	for _, s := range segs[:len(segs)-1] {
		if m.Fields == nil {
			m.Fields = map[string]*commonpb.Value{}
		}
		next := m.Fields[s].GetMapValue()
		if next == nil {
			next = &commonpb.MapValue{}
			m.Fields[s] = &commonpb.Value{ValueType: &commonpb.Value_MapValue{MapValue: next}}
		}
		m = next
	}
	last := segs[len(segs)-1]
	if v == nil {
		delete(m.Fields, last)
		return
	}
	if m.Fields == nil {
		m.Fields = map[string]*commonpb.Value{}
	}
	m.Fields[last] = v
}

func valTypeRank(v *commonpb.Value) int {
	switch v.GetValueType().(type) {
	case nil, *commonpb.Value_NullValue:
		return 0
	case *commonpb.Value_BooleanValue:
		return 1
	case *commonpb.Value_IntegerValue, *commonpb.Value_FloatValue, *commonpb.Value_DoubleValue:
		return 2
	case *commonpb.Value_TimestampValue:
		return 3
	case *commonpb.Value_StringValue:
		return 4
	case *commonpb.Value_BytesValue:
		return 5
	case *commonpb.Value_ReferenceValue:
		return 6
	case *commonpb.Value_ArrayValue:
		return 7
	}
	return 8
}

func numFloat(v *commonpb.Value) float64 {
	switch x := v.GetValueType().(type) {
	case *commonpb.Value_IntegerValue:
		return float64(x.IntegerValue)
	case *commonpb.Value_FloatValue:
		return float64(x.FloatValue)
	case *commonpb.Value_DoubleValue:
		return x.DoubleValue
	}
	return 0
}

func cmpIntQ(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpInt64Q(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func btoiQ(b bool) int {
	if b {
		return 1
	}
	return 0
}

func compareVals(a, b *commonpb.Value) int {
	if c := cmpIntQ(valTypeRank(a), valTypeRank(b)); c != 0 {
		return c
	}
	switch valTypeRank(a) {
	case 1:
		return cmpIntQ(btoiQ(a.GetBooleanValue()), btoiQ(b.GetBooleanValue()))
	case 2:
		if ai, aok := a.GetValueType().(*commonpb.Value_IntegerValue); aok {
			if bi, bok := b.GetValueType().(*commonpb.Value_IntegerValue); bok {
				return cmpInt64Q(ai.IntegerValue, bi.IntegerValue)
			}
		}
		x, y := numFloat(a), numFloat(b)
		switch {
		case math.IsNaN(x) && math.IsNaN(y):
			return 0
		case math.IsNaN(x) || x < y:
			return -1
		case math.IsNaN(y) || x > y:
			return 1
		}
		return 0
	case 3:
		ta, tb := a.GetTimestampValue(), b.GetTimestampValue()
		if c := cmpInt64Q(ta.GetSeconds(), tb.GetSeconds()); c != 0 {
			return c
		}
		return cmpIntQ(int(ta.GetNanos()), int(tb.GetNanos()))
	case 4:
		return strings.Compare(a.GetStringValue(), b.GetStringValue())
	case 5:
		return bytes.Compare(a.GetBytesValue(), b.GetBytesValue())
	case 6:
		return strings.Compare(a.GetReferenceValue(), b.GetReferenceValue())
	case 7:
		av, bv := a.GetArrayValue().GetValues(), b.GetArrayValue().GetValues()
		for i := 0; i < len(av) && i < len(bv); i++ {
			if c := compareVals(av[i], bv[i]); c != 0 {
				return c
			}
		}
		return cmpIntQ(len(av), len(bv))
	case 8:
		if proto.Equal(a, b) {
			return 0
		}
		ab, _ := proto.MarshalOptions{Deterministic: true}.Marshal(a)
		bb, _ := proto.MarshalOptions{Deterministic: true}.Marshal(b)
		return bytes.Compare(ab, bb)
	}
	return 0
}

func inArrayQ(arr *commonpb.ArrayValue, v *commonpb.Value) bool {
	for _, x := range arr.GetValues() {
		if compareVals(x, v) == 0 {
			return true
		}
	}
	return false
}

func matchesFilter(f *ugcpb.StructuredQuery_Filter, fields *commonpb.MapValue) bool {
	switch x := f.GetFilterType().(type) {
	case nil:
		return true
	case *ugcpb.StructuredQuery_Filter_CompositeFilter:
		for _, sub := range x.CompositeFilter.GetFilters() {
			if !matchesFilter(sub, fields) {
				return false
			}
		}
		return true
	case *ugcpb.StructuredQuery_Filter_UnaryFilter:
		v := lookupFieldQ(fields, x.UnaryFilter.GetField().GetFieldPath())
		switch x.UnaryFilter.GetOp() {
		case ugcpb.StructuredQuery_UnaryFilter_IS_NULL:
			_, isNull := v.GetValueType().(*commonpb.Value_NullValue)
			return isNull
		case ugcpb.StructuredQuery_UnaryFilter_IS_NAN:
			return valTypeRank(v) == 2 && math.IsNaN(numFloat(v))
		}
		return false
	case *ugcpb.StructuredQuery_Filter_FieldFilter:
		ff := x.FieldFilter
		v := lookupFieldQ(fields, ff.GetField().GetFieldPath())
		if v == nil {
			return false
		}
		want := ff.GetValue()
		c := compareVals(v, want)
		sameType := valTypeRank(v) == valTypeRank(want)
		switch ff.GetOp() {
		case ugcpb.StructuredQuery_FieldFilter_LESS_THAN:
			return sameType && c < 0
		case ugcpb.StructuredQuery_FieldFilter_LESS_THAN_OR_EQUAL:
			return sameType && c <= 0
		case ugcpb.StructuredQuery_FieldFilter_GREATER_THAN:
			return sameType && c > 0
		case ugcpb.StructuredQuery_FieldFilter_GREATER_THAN_OR_EQUAL:
			return sameType && c >= 0
		case ugcpb.StructuredQuery_FieldFilter_EQUAL:
			return c == 0
		case ugcpb.StructuredQuery_FieldFilter_NOT_EQUAL:
			return c != 0
		case ugcpb.StructuredQuery_FieldFilter_ARRAY_CONTAINS:
			return inArrayQ(v.GetArrayValue(), want)
		case ugcpb.StructuredQuery_FieldFilter_IN:
			return inArrayQ(want.GetArrayValue(), v)
		case ugcpb.StructuredQuery_FieldFilter_NOT_IN:
			return !inArrayQ(want.GetArrayValue(), v)
		case ugcpb.StructuredQuery_FieldFilter_ARRAY_CONTAINS_ANY:
			for _, w := range want.GetArrayValue().GetValues() {
				if inArrayQ(v.GetArrayValue(), w) {
					return true
				}
			}
		}
		return false
	}
	return false
}

func inCollectionQ(path, parent, coll string, all bool) bool {
	rest := path
	if parent != "" {
		if !strings.HasPrefix(path, parent+"/") {
			return false
		}
		rest = path[len(parent)+1:]
	}
	segs := strings.Split(rest, "/")
	if len(segs) < 2 || len(segs)%2 != 0 {
		return false
	}
	if !all {
		return len(segs) == 2 && segs[0] == coll
	}
	return segs[len(segs)-2] == coll
}

type queryDoc struct {
	path   string
	fields *commonpb.MapValue
	doc    *ugcpb.Document
}

func evalStructuredQuery(q *ugcpb.StructuredQuery, parent string, all []queryDoc, maxLimit int) ([]*ugcpb.Document, int32) {
	var sel []queryDoc
	for _, d := range all {
		in := len(q.GetFrom()) == 0
		for _, c := range q.GetFrom() {
			if inCollectionQ(d.path, parent, c.GetCollectionId(), c.GetAllDescendants()) {
				in = true
			}
		}
		if !in || !matchesFilter(q.GetWhere(), d.fields) {
			continue
		}
		ok := true
		for _, o := range q.GetOrderBy() {
			if lookupFieldQ(d.fields, o.GetField().GetFieldPath()) == nil && o.GetField().GetFieldPath() != "__name__" {
				ok = false
			}
		}
		if ok {
			sel = append(sel, d)
		}
	}
	key := func(d queryDoc, o *ugcpb.StructuredQuery_Order) *commonpb.Value {
		if o.GetField().GetFieldPath() == "__name__" {
			return &commonpb.Value{ValueType: &commonpb.Value_ReferenceValue{ReferenceValue: d.path}}
		}
		return lookupFieldQ(d.fields, o.GetField().GetFieldPath())
	}
	cmp := func(a, b queryDoc) int {
		for _, o := range q.GetOrderBy() {
			c := compareVals(key(a, o), key(b, o))
			if o.GetDirection() == ugcpb.StructuredQuery_Order_DESCENDING {
				c = -c
			}
			if c != 0 {
				return c
			}
		}
		return strings.Compare(a.path, b.path)
	}
	sort.SliceStable(sel, func(i, j int) bool { return cmp(sel[i], sel[j]) < 0 })

	cursorCmp := func(d queryDoc, c *ugcpb.Cursor) int {
		for i, v := range c.GetValues() {
			if i >= len(q.GetOrderBy()) {
				break
			}
			o := q.GetOrderBy()[i]
			x := compareVals(key(d, o), v)
			if o.GetDirection() == ugcpb.StructuredQuery_Order_DESCENDING {
				x = -x
			}
			if x != 0 {
				return x
			}
		}
		return 0
	}
	if c := q.GetStartAt(); c != nil {
		kept := sel[:0]
		for _, d := range sel {
			x := cursorCmp(d, c)
			if x > 0 || (x == 0 && c.GetBefore()) {
				kept = append(kept, d)
			}
		}
		sel = kept
	}
	if c := q.GetEndAt(); c != nil {
		kept := sel[:0]
		for _, d := range sel {
			x := cursorCmp(d, c)
			if x < 0 || (x == 0 && !c.GetBefore()) {
				kept = append(kept, d)
			}
		}
		sel = kept
	}

	skipped := int32(0)
	if off := int(q.GetOffset()); off > 0 {
		if off > len(sel) {
			off = len(sel)
		}
		sel, skipped = sel[off:], int32(off)
	}
	limit := maxLimit
	if l := q.GetLimit(); l != nil && int(l.GetValue()) >= 0 && int(l.GetValue()) < limit {
		limit = int(l.GetValue())
	}
	if len(sel) > limit {
		sel = sel[:limit]
	}
	out := make([]*ugcpb.Document, 0, len(sel))
	for _, d := range sel {
		out = append(out, projectDoc(d.doc, q.GetSelect()))
	}
	return out, skipped
}

func projectDoc(d *ugcpb.Document, p *ugcpb.StructuredQuery_Projection) *ugcpb.Document {
	out := proto.Clone(d).(*ugcpb.Document)
	if p == nil {
		return out
	}
	kept := &commonpb.MapValue{}
	for _, f := range p.GetFields() {
		if v := lookupFieldQ(d.GetFields(), f.GetFieldPath()); v != nil {
			setFieldQ(kept, f.GetFieldPath(), proto.Clone(v).(*commonpb.Value))
		}
	}
	out.Fields = kept
	return out
}

func applyReadMask(d *ugcpb.Document, m *fieldmaskpb.FieldMask) *ugcpb.Document {
	paths := m.GetPaths()
	if len(paths) == 0 {
		return d
	}
	p := &ugcpb.StructuredQuery_Projection{}
	for _, raw := range paths {
		f := strings.TrimSpace(raw)
		// Document-level FieldMask paths requesting all fields (e.g. "fields", "*", "fields.*",
		// or an empty path) must return the full Document.fields payload intact.
		if f == "" || f == "*" || f == "fields" || f == "fields.*" {
			return d
		}
		// Strip protobuf Document-level "fields." prefix when projecting specific subfields.
		if strings.HasPrefix(f, "fields.") {
			f = strings.TrimPrefix(f, "fields.")
			if f == "" || f == "*" {
				return d
			}
		}
		// Top-level Document metadata fields are not keys inside Document.fields.
		if f == "name" || f == "create_time" || f == "update_time" {
			continue
		}
		p.Fields = append(p.Fields, &ugcpb.StructuredQuery_FieldReference{FieldPath: f})
	}
	if len(p.Fields) == 0 {
		out := proto.Clone(d).(*ugcpb.Document)
		out.Fields = &commonpb.MapValue{}
		return out
	}
	return projectDoc(d, p)
}
