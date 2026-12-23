package fuzztest

import (
	"net/netip"
	"reflect"
	"slices"
	"time"
	"unsafe"
)

// Held is how many bytes of memory a value keeps from being freed, apart from the
// value itself. It counts what several parts share once. Unlike the runtime's own
// numbers, it is exact enough for one small value and needs no garbage collection.
func Held(value any) int {
	h := holder{seen: map[unsafe.Pointer]bool{}}
	h.visit(reflect.ValueOf(value))
	return h.size
}

type holder struct {
	seen map[unsafe.Pointer]bool
	size int
}

func (h *holder) allocation(at unsafe.Pointer, size int) (isNew bool) {
	if size == 0 || h.seen[at] {
		return false
	}
	h.seen[at] = true
	// Go rounds an allocation up, and append shows to what.
	h.size += cap(append([]byte(nil), make([]byte, size)...))
	return true
}

// shared are types that point to a zone, which the whole process shares.
var shared = []reflect.Type{reflect.TypeFor[netip.Addr](), reflect.TypeFor[time.Time]()}

func (h *holder) visit(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		text := v.String()
		h.allocation(unsafe.Pointer(unsafe.StringData(text)), len(text))
	case reflect.Pointer:
		if !v.IsNil() && h.allocation(v.UnsafePointer(), int(v.Type().Elem().Size())) {
			h.visit(v.Elem())
		}
	case reflect.Interface:
		if !v.IsNil() {
			h.visit(v.Elem())
		}
	case reflect.Slice:
		if h.allocation(v.UnsafePointer(), v.Cap()*int(v.Type().Elem().Size())) && mayHold(v.Type().Elem()) {
			for i := range v.Len() {
				h.visit(v.Index(i))
			}
		}
	case reflect.Struct:
		if slices.Contains(shared, v.Type()) {
			return
		}
		for i := range v.NumField() {
			h.visit(v.Field(i))
		}
	case reflect.Map, reflect.Chan, reflect.Func, reflect.Array:
		panic("Held cannot measure a " + v.Type().String())
	}
}

func mayHold(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.String, reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Struct:
		return true
	}
	return false
}
