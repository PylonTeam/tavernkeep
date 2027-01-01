package worldgen

import (
	"bytes"
	"encoding/binary"
)

func sampleWorld() []byte {
	b := new(bytes.Buffer)
	i32 := func(n int32) { _ = binary.Write(b, binary.LittleEndian, n) }
	text := func(s string) { b.WriteByte(byte(len(s))); b.WriteString(s) }
	i32(279)
	b.WriteString("relogic\x02")
	b.Write(make([]byte, 12))
	b.Write([]byte{11, 0})
	i32(159)
	for i := 0; i < 10; i++ {
		i32(int32(400 + i*100))
	}
	b.Write(make([]byte, 159-b.Len()))
	text("Adventure 42")
	text("12345")
	b.Write(make([]byte, 24))
	i32(2244)
	b.Write(make([]byte, 16))
	i32(1800)
	i32(6400)
	i32(1)
	b.Write(make([]byte, 132))
	b.WriteByte(1)
	b.Write(make([]byte, 1300-b.Len()))
	b.WriteByte(1)
	text("Adventure 42")
	i32(2244)
	return b.Bytes()
}
