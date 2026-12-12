// Package amf encodes and decodes the AMF0 values that RTMP commands carry.
package amf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
)

const (
	markerNumber      = 0x00
	markerBoolean     = 0x01
	markerString      = 0x02
	markerObject      = 0x03
	markerNull        = 0x05
	markerUndefined   = 0x06
	markerReference   = 0x07
	markerECMAArray   = 0x08
	markerObjectEnd   = 0x09
	markerStrictArray = 0x0a
	markerDate        = 0x0b
	markerLongString  = 0x0c
)

// Object is an AMF0 anonymous object. Keys are written in sorted order so that the output is stable.
type Object map[string]any

// ECMAArray is an AMF0 associative array, as onMetaData carries.
type ECMAArray map[string]any

// Null is AMF0 null.
type Null struct{}

// Undefined is AMF0 undefined.
type Undefined struct{}

// Encode writes the values one after another.
func Encode(values ...any) ([]byte, error) {
	var b bytes.Buffer
	for _, v := range values {
		if err := encodeValue(&b, v); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

// MustEncode is Encode for values known to be encodable.
func MustEncode(values ...any) []byte {
	b, err := Encode(values...)
	if err != nil {
		panic(err)
	}
	return b
}

func encodeValue(b *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil, Null:
		b.WriteByte(markerNull)
	case Undefined:
		b.WriteByte(markerUndefined)
	case float64:
		b.WriteByte(markerNumber)
		_ = binary.Write(b, binary.BigEndian, math.Float64bits(x))
	case int:
		return encodeValue(b, float64(x))
	case int64:
		return encodeValue(b, float64(x))
	case uint32:
		return encodeValue(b, float64(x))
	case bool:
		b.WriteByte(markerBoolean)
		if x {
			b.WriteByte(1)
		} else {
			b.WriteByte(0)
		}
	case string:
		if len(x) > math.MaxUint16 {
			b.WriteByte(markerLongString)
			_ = binary.Write(b, binary.BigEndian, uint32(len(x)))
		} else {
			b.WriteByte(markerString)
			_ = binary.Write(b, binary.BigEndian, uint16(len(x)))
		}
		b.WriteString(x)
	case Object:
		b.WriteByte(markerObject)
		if err := encodeProps(b, x); err != nil {
			return err
		}
	case map[string]any:
		return encodeValue(b, Object(x))
	case ECMAArray:
		b.WriteByte(markerECMAArray)
		_ = binary.Write(b, binary.BigEndian, uint32(len(x)))
		if err := encodeProps(b, x); err != nil {
			return err
		}
	case []any:
		b.WriteByte(markerStrictArray)
		_ = binary.Write(b, binary.BigEndian, uint32(len(x)))
		for _, e := range x {
			if err := encodeValue(b, e); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("amf: cannot encode %T", v)
	}
	return nil
}

func encodeProps(b *bytes.Buffer, m map[string]any) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if len(k) > math.MaxUint16 {
			return errors.New("amf: key too long")
		}
		_ = binary.Write(b, binary.BigEndian, uint16(len(k)))
		b.WriteString(k)
		if err := encodeValue(b, m[k]); err != nil {
			return err
		}
	}
	b.Write([]byte{0, 0, markerObjectEnd})
	return nil
}

// Decode reads every value in data.
func Decode(data []byte) ([]any, error) {
	r := bytes.NewReader(data)
	var out []any
	for r.Len() > 0 {
		v, err := decodeValue(r, 0)
		if err != nil {
			return out, err
		}
		out = append(out, v)
	}
	return out, nil
}

const maxDepth = 32

func decodeValue(r *bytes.Reader, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("amf: nested too deeply")
	}
	m, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	switch m {
	case markerNumber:
		var u uint64
		if err := binary.Read(r, binary.BigEndian, &u); err != nil {
			return nil, err
		}
		return math.Float64frombits(u), nil
	case markerBoolean:
		c, err := r.ReadByte()
		return c != 0, err
	case markerString:
		return readString16(r)
	case markerLongString:
		var n uint32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return nil, err
		}
		return readN(r, int(n))
	case markerObject:
		return decodeProps(r, depth)
	case markerECMAArray:
		var n uint32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return nil, err
		}
		o, err := decodeProps(r, depth)
		return ECMAArray(o), err
	case markerStrictArray:
		var n uint32
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return nil, err
		}
		if int(n) > r.Len() {
			return nil, errors.New("amf: array longer than its data")
		}
		arr := make([]any, 0, n)
		for i := uint32(0); i < n; i++ {
			v, err := decodeValue(r, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	case markerDate:
		var ms uint64
		if err := binary.Read(r, binary.BigEndian, &ms); err != nil {
			return nil, err
		}
		var tz int16
		if err := binary.Read(r, binary.BigEndian, &tz); err != nil {
			return nil, err
		}
		return math.Float64frombits(ms), nil
	case markerNull:
		return Null{}, nil
	case markerUndefined:
		return Undefined{}, nil
	case markerReference:
		var idx uint16
		err := binary.Read(r, binary.BigEndian, &idx)
		return Undefined{}, err
	default:
		return nil, fmt.Errorf("amf: unsupported marker 0x%02x", m)
	}
}

func decodeProps(r *bytes.Reader, depth int) (Object, error) {
	o := Object{}
	for {
		k, err := readString16(r)
		if err != nil {
			return nil, err
		}
		if k == "" {
			end, err := r.ReadByte()
			if err != nil {
				return nil, err
			}
			if end != markerObjectEnd {
				return nil, fmt.Errorf("amf: empty key followed by 0x%02x, not the object end", end)
			}
			return o, nil
		}
		v, err := decodeValue(r, depth+1)
		if err != nil {
			return nil, err
		}
		o[k] = v
	}
}

func readString16(r *bytes.Reader) (string, error) {
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return "", err
	}
	return readN(r, int(n))
}

func readN(r *bytes.Reader, n int) (string, error) {
	if n > r.Len() {
		return "", io.ErrUnexpectedEOF
	}
	buf := make([]byte, n)
	_, err := io.ReadFull(r, buf)
	return string(buf), err
}

// String returns v as a string, or "".
func String(v any) string {
	s, _ := v.(string)
	return s
}

// Number returns v as a float64, or 0.
func Number(v any) float64 {
	f, _ := v.(float64)
	return f
}

// Props returns v as a property map, or nil.
func Props(v any) map[string]any {
	switch x := v.(type) {
	case Object:
		return x
	case ECMAArray:
		return x
	}
	return nil
}
