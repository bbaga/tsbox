package tsbox

import (
	_ "embed"
	"errors"
	"fmt"
)

// qjs.wasm is vendored from github.com/fastschema/qjs v0.0.6
// (sha256 88fcbeead33cca3ec8394feb0fb3eec8047ec9ac5062aba7a63799cee11989b7).
// Pinning it here also lets you swap in your own hardened build later.
//
//go:embed qjs.wasm
var qjsWasm []byte

const wasmPageSize = 64 << 10

// withMemoryMax rewrites the module's memory section so its linear memory
// cannot grow beyond maxBytes. This is the real memory cap: qjs's
// Option.MemoryLimit (QuickJS's JS_SetMemoryLimit) is not effective in v0.0.6,
// and without a declared maximum a guest can grow to the full 4 GiB wasm32
// address space. When memory.grow fails, malloc returns NULL and QuickJS
// raises a catchable "out of memory" error.
func withMemoryMax(bin []byte, maxBytes int) ([]byte, error) {
	maxPages := uint32(maxBytes / wasmPageSize)
	if len(bin) < 8 || string(bin[:4]) != "\x00asm" {
		return nil, errors.New("not a wasm module")
	}
	p := 8
	for p < len(bin) {
		id := bin[p]
		size, n, err := readLEB(bin[p+1:])
		if err != nil {
			return nil, err
		}
		start, end := p+1+n, p+1+n+int(size)
		if end > len(bin) {
			return nil, errors.New("truncated section")
		}
		if id != 5 { // memory section
			p = end
			continue
		}
		body := bin[start:end]
		count, k, err := readLEB(body)
		if err != nil || count != 1 {
			return nil, fmt.Errorf("expected exactly one memory, got %d", count)
		}
		flags := body[k]
		if flags&^0x01 != 0 {
			return nil, fmt.Errorf("unsupported memory flags %#x (shared or memory64)", flags)
		}
		minPages, m, err := readLEB(body[k+1:])
		if err != nil {
			return nil, err
		}
		if flags&0x01 != 0 {
			oldMax, _, err := readLEB(body[k+1+m:])
			if err != nil {
				return nil, err
			}
			maxPages = min(maxPages, oldMax)
		}
		if maxPages < minPages {
			return nil, fmt.Errorf("memory limit %d pages below module minimum %d", maxPages, minPages)
		}
		newBody := append([]byte{1, 0x01}, appendLEB(nil, minPages)...)
		newBody = appendLEB(newBody, maxPages)

		out := make([]byte, 0, len(bin)+8)
		out = append(out, bin[:p]...)
		out = append(out, 5)
		out = appendLEB(out, uint32(len(newBody)))
		out = append(out, newBody...)
		out = append(out, bin[end:]...)
		return out, nil
	}
	return nil, errors.New("module has no memory section (memory imported?)")
}

func readLEB(b []byte) (uint32, int, error) {
	var v uint32
	for i := 0; i < len(b) && i < 5; i++ {
		v |= uint32(b[i]&0x7f) << (7 * i)
		if b[i]&0x80 == 0 {
			return v, i + 1, nil
		}
	}
	return 0, 0, errors.New("bad LEB128")
}

func appendLEB(b []byte, v uint32) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b = append(b, c|0x80)
			continue
		}
		return append(b, c)
	}
}
