package amf

import (
	"reflect"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	in := []any{"connect", 1.0, Object{"app": "live2", "n": 3.5, "ok": true, "nested": Object{"x": Null{}}},
		Null{}, ECMAArray{"width": 1280.0}, []any{1.0, "a"}}
	b, err := Encode(in...)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("got %#v, want %#v", out, in)
	}
}

func TestDecodeRejectsTruncated(t *testing.T) {
	b := MustEncode("onStatus", 0.0, Object{"code": "NetStream.Publish.Start"})
	if _, err := Decode(b[:len(b)-5]); err == nil {
		t.Fatal("a truncated object decoded without an error")
	}
}
