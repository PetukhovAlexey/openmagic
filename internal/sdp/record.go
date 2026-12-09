package sdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

const attrHIDDescriptorList = 0x0206

// element is one SDP data element: header and value ranges within a buffer.
type element struct {
	typ        byte
	start, end int // whole element
	body       int // start of the value
}

func parseElement(b []byte, off int) (element, error) {
	if off >= len(b) {
		return element{}, errors.New("sdp: truncated")
	}
	h := b[off]
	e := element{typ: h >> 3, start: off}
	size, n := 0, 1
	switch idx := h & 7; {
	case e.typ == 0:
		size = 0
	case idx <= 4:
		size = 1 << idx
	case idx == 5:
		if off+2 > len(b) {
			return e, errors.New("sdp: truncated")
		}
		size, n = int(b[off+1]), 2
	case idx == 6:
		if off+3 > len(b) {
			return e, errors.New("sdp: truncated")
		}
		size, n = int(binary.BigEndian.Uint16(b[off+1:])), 3
	default:
		if off+5 > len(b) {
			return e, errors.New("sdp: truncated")
		}
		size, n = int(binary.BigEndian.Uint32(b[off+1:])), 5
	}
	e.body, e.end = off+n, off+n+size
	if e.end > len(b) {
		return e, errors.New("sdp: truncated")
	}
	return e, nil
}

// parseIn parses an element that must lie within its parent (which ends at end).
func parseIn(b []byte, off, end int) (element, error) {
	e, err := parseElement(b[:end], off)
	if err != nil {
		return e, fmt.Errorf("%w (in its parent element)", err)
	}
	return e, nil
}

// header encodes a sequence (6) or text (4) header with the smallest length field.
func header(typ byte, size int) []byte {
	switch {
	case size < 0x100:
		return []byte{typ<<3 | 5, byte(size)}
	case size < 0x10000:
		return []byte{typ<<3 | 6, byte(size >> 8), byte(size)}
	}
	return []byte{typ<<3 | 7, byte(size >> 24), byte(size >> 16), byte(size >> 8), byte(size)}
}

const typeText, typeSeq = 4, 6

// descriptorAttr finds the value of attribute 0x0206 in an SDP record.
func descriptorAttr(record []byte) (top element, value element, err error) {
	if top, err = parseElement(record, 0); err != nil {
		return
	}
	if top.typ != typeSeq {
		return top, value, errors.New("sdp: record is not a sequence")
	}
	for off := top.body; off < top.end; {
		id, err := parseIn(record, off, top.end)
		if err != nil {
			return top, value, err
		}
		val, err := parseIn(record, id.end, top.end)
		if err != nil {
			return top, value, err
		}
		if id.typ == 1 && id.end-id.body == 2 && binary.BigEndian.Uint16(record[id.body:]) == attrHIDDescriptorList {
			return top, val, nil
		}
		off = val.end
	}
	return top, value, errors.New("sdp: no HID descriptor list")
}

// Descriptor returns the report descriptor (class descriptor type 0x22) of a record.
func Descriptor(record []byte) ([]byte, error) {
	_, list, err := descriptorAttr(record)
	if err != nil {
		return nil, err
	}
	for off := list.body; off < list.end; {
		item, err := parseIn(record, off, list.end)
		if err != nil {
			return nil, err
		}
		kind, err := parseIn(record, item.body, item.end)
		if err != nil {
			return nil, err
		}
		data, err := parseIn(record, kind.end, item.end)
		if err != nil {
			return nil, err
		}
		if kind.end-kind.body == 1 && record[kind.body] == 0x22 {
			return record[data.body:data.end], nil
		}
		off = item.end
	}
	return nil, errors.New("sdp: no report descriptor")
}

// WithDescriptor returns a copy of record whose HID descriptor list holds only desc.
func WithDescriptor(record, desc []byte) ([]byte, error) {
	top, list, err := descriptorAttr(record)
	if err != nil {
		return nil, err
	}
	inner := append([]byte{0x08, 0x22}, append(header(typeText, len(desc)), desc...)...)
	item := append(header(typeSeq, len(inner)), inner...)
	newList := append(header(typeSeq, len(item)), item...)
	body := concat(record[top.body:list.start], newList, record[list.end:top.end])
	out := append(header(typeSeq, len(body)), body...)
	if got, err := Descriptor(out); err != nil || !bytes.Equal(got, desc) {
		return nil, fmt.Errorf("sdp: patched record does not read back: %v", err)
	}
	return out, nil
}
