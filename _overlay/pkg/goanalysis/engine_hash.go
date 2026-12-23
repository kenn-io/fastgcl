package goanalysis

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// maxFactDepth bounds hashFact on a cyclic value, which gob cannot encode either.
const maxFactDepth = 200

// hashFact writes the content of a decoded fact to w. Equal facts write equal
// bytes in every run. Their gob encodings do not: gob numbers types in the order
// a process first meets them, and writes maps in random order.
func hashFact(to io.Writer, fact any) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("hash %T: %v", fact, p)
		}
	}()
	w := bufio.NewWriter(to)
	hashValue(w, reflect.ValueOf(fact), false, 0)
	return w.Flush()
}

// hashValue covers what gob transmits, which is the exported fields. In a type
// with its own encoding all fields count, because decoding left only
// transmitted data in them.
func hashValue(w *bufio.Writer, v reflect.Value, all bool, depth int) {
	if depth > maxFactDepth {
		panic("too deep")
	}
	if !v.IsValid() {
		w.WriteString("invalid;")
		return
	}
	all = all || encodesItself(v.Type())

	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			w.WriteString("nil;")
			return
		}
		hashValue(w, v.Elem(), all, depth+1)
	case reflect.Interface:
		if v.IsNil() {
			w.WriteString("nil;")
			return
		}
		w.WriteString(v.Elem().Type().String())
		w.WriteByte(':')
		hashValue(w, v.Elem(), all, depth+1)
	case reflect.Struct:
		t := v.Type()
		w.WriteString("struct ")
		writeInt(w, int64(t.NumField()), '{')
		for i := range t.NumField() {
			if (all || t.Field(i).IsExported()) && !repeatsOtherFields(t, i) {
				writeInt(w, int64(i), ':')
				hashValue(w, v.Field(i), all, depth+1)
			}
		}
		w.WriteString("}")
	case reflect.Slice, reflect.Array:
		w.WriteString("list ")
		writeInt(w, int64(v.Len()), '[')
		for i := range v.Len() {
			hashValue(w, v.Index(i), all, depth+1)
		}
		w.WriteString("]")
	case reflect.Map:
		entries := make([][]byte, 0, v.Len())
		for iter := v.MapRange(); iter.Next(); {
			h := sha256.New()
			b := bufio.NewWriter(h)
			hashValue(b, iter.Key(), all, depth+1)
			b.WriteString("=>")
			hashValue(b, iter.Value(), all, depth+1)
			b.Flush()
			entries = append(entries, h.Sum(nil))
		}
		slices.SortFunc(entries, bytes.Compare)
		fmt.Fprintf(w, "map %d{%x}", len(entries), entries)
	case reflect.String:
		writeInt(w, int64(v.Len()), ':')
		w.WriteString(v.String())
		w.WriteByte(';')
	case reflect.Bool:
		fmt.Fprintf(w, "%t;", v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		writeInt(w, v.Int(), ';')
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		fmt.Fprintf(w, "%d;", v.Uint())
	case reflect.Float32, reflect.Float64:
		fmt.Fprintf(w, "%x;", math.Float64bits(v.Float()))
	case reflect.Complex64, reflect.Complex128:
		c := v.Complex()
		fmt.Fprintf(w, "%x,%x;", math.Float64bits(real(c)), math.Float64bits(imag(c)))
	default: // func, chan and unsafe.Pointer, which gob skips
		w.WriteString("skipped;")
	}
}

// repeatsOtherFields reports whether field i of t is known to hold nothing but
// what other fields hold. NilAway's ordered map has an index of its pairs, and
// its facts are large.
func repeatsOtherFields(t reflect.Type, i int) bool {
	return t.PkgPath() == "go.uber.org/nilaway/util/orderedmap" &&
		strings.HasPrefix(t.Name(), "OrderedMap[") && t.Field(i).Name == "inner"
}

var gobEncoderType = reflect.TypeFor[gob.GobEncoder]()

func encodesItself(t reflect.Type) bool {
	return t.Implements(gobEncoderType) || t.Kind() != reflect.Pointer && t.Kind() != reflect.Interface && reflect.PointerTo(t).Implements(gobEncoderType)
}

func writeInt(w *bufio.Writer, i int64, end byte) {
	w.Write(strconv.AppendInt(w.AvailableBuffer(), i, 10))
	w.WriteByte(end)
}
