package goanalysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"
)

// maxFactDepth bounds hashFact on a cyclic value, which gob cannot encode either.
const maxFactDepth = 200

// hashFact writes the content of a fact to w. Equal facts write equal bytes in
// every run. Their gob encodings do not: gob numbers types in the order a
// process first meets them, and writes maps in random order.
func hashFact(w io.Writer, fact any) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("hash %T: %v", fact, p)
		}
	}()
	hashValue(w, reflect.ValueOf(fact), false, 0)
	return nil
}

// hashValue covers what gob transmits, which is the exported fields. A type
// with its own encoding is decoded again, and then all its fields count,
// because only transmitted data is left in them.
func hashValue(w io.Writer, v reflect.Value, decoded bool, depth int) {
	if depth > maxFactDepth {
		panic("too deep")
	}
	if !v.IsValid() {
		io.WriteString(w, "invalid;")
		return
	}
	if !decoded {
		if enc, ok := gobEncoder(v); ok {
			data, err := enc.GobEncode()
			if err != nil {
				panic(err)
			}
			t := v.Type()
			if t.Kind() == reflect.Pointer {
				t = t.Elem()
			}
			fresh := reflect.New(t)
			dec, ok := fresh.Interface().(gob.GobDecoder)
			if !ok {
				panic("no GobDecode method")
			}
			if err := dec.GobDecode(bytes.Clone(data)); err != nil {
				panic(err)
			}
			v, decoded = fresh.Elem(), true
		}
	}

	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			io.WriteString(w, "nil;")
			return
		}
		hashValue(w, v.Elem(), decoded, depth+1)
	case reflect.Interface:
		if v.IsNil() {
			io.WriteString(w, "nil;")
			return
		}
		fmt.Fprintf(w, "%s:", v.Elem().Type())
		hashValue(w, v.Elem(), decoded, depth+1)
	case reflect.Struct:
		t := v.Type()
		fmt.Fprintf(w, "struct %d{", t.NumField())
		for i := range t.NumField() {
			if (decoded || t.Field(i).IsExported()) && !repeatsOtherFields(t, i) {
				fmt.Fprintf(w, "%d:", i)
				hashValue(w, v.Field(i), decoded, depth+1)
			}
		}
		io.WriteString(w, "}")
	case reflect.Slice, reflect.Array:
		fmt.Fprintf(w, "list %d[", v.Len())
		for i := range v.Len() {
			hashValue(w, v.Index(i), decoded, depth+1)
		}
		io.WriteString(w, "]")
	case reflect.Map:
		entries := make([][]byte, 0, v.Len())
		for iter := v.MapRange(); iter.Next(); {
			h := sha256.New()
			hashValue(h, iter.Key(), decoded, depth+1)
			io.WriteString(h, "=>")
			hashValue(h, iter.Value(), decoded, depth+1)
			entries = append(entries, h.Sum(nil))
		}
		slices.SortFunc(entries, bytes.Compare)
		fmt.Fprintf(w, "map %d{%x}", len(entries), entries)
	case reflect.String:
		fmt.Fprintf(w, "%d:%s;", v.Len(), v.String())
	case reflect.Bool:
		fmt.Fprintf(w, "%t;", v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		fmt.Fprintf(w, "%d;", v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		fmt.Fprintf(w, "%d;", v.Uint())
	case reflect.Float32, reflect.Float64:
		fmt.Fprintf(w, "%x;", math.Float64bits(v.Float()))
	case reflect.Complex64, reflect.Complex128:
		c := v.Complex()
		fmt.Fprintf(w, "%x,%x;", math.Float64bits(real(c)), math.Float64bits(imag(c)))
	default: // func, chan and unsafe.Pointer, which gob skips
		io.WriteString(w, "skipped;")
	}
}

// repeatsOtherFields reports whether field i of t is known to hold nothing but
// what other fields hold. NilAway's ordered map has an index of its pairs, and
// its facts are large.
func repeatsOtherFields(t reflect.Type, i int) bool {
	return t.PkgPath() == "go.uber.org/nilaway/util/orderedmap" &&
		strings.HasPrefix(t.Name(), "OrderedMap[") && t.Field(i).Name == "inner"
}

func gobEncoder(v reflect.Value) (gob.GobEncoder, bool) {
	if !v.CanInterface() || v.Kind() == reflect.Pointer && v.IsNil() || v.Kind() == reflect.Interface {
		return nil, false
	}
	if enc, ok := v.Interface().(gob.GobEncoder); ok {
		return enc, true
	}
	if v.CanAddr() {
		enc, ok := v.Addr().Interface().(gob.GobEncoder)
		return enc, ok
	}
	return nil, false
}
