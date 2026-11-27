package netease

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// 独立参考向量：api-enhanced util/ncbl.js（Node 24 Zstandard）产出，
// 经 Coda 的 Swift 实现校验过。固定 key/uuid/sequence/压缩体后应逐字节一致。
const (
	refRSA            = "dda20437ce173c34273cb03bffb85db8f3ce53bc2f1334a752303d26890094af"
	refRSAHigh        = "252ac1f11d30cb90119ff60a8e65b85a40ab0c0500d9c0b5a80d3bdcaf57e6a0"
	refCompressedBody = "KLUv/SAc4QAAMTcwMDAwMDAwMAFfcGx2AXsiaWQiOiIxMjMifQ=="
	refPacket         = "TkNCTAMAAABkAAABAgMEBQYHCAkKCwwNDg/dogQ3zhc8NCc8sDv/uF24885TvC8TNKdSMD0miQCUr2QAAABkAAAAKwAAAENDGgACx7mljq5gKFlL731GNU9hJuowrTdP3ze7pCUAZAAAACDgHQ7pApR1IiET6Lw3KwN+EKM9eLnxkE+/erNhPkdglK1LWUI="
)

func TestNCBLRSAWrapVector(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	if got := hex.EncodeToString(ncblRSAWrap(key)); got != refRSA {
		t.Fatalf("rsaWrap 不符：\n got %s\nwant %s", got, refRSA)
	}
	high := append([]byte{0xa2}, bytes.Repeat([]byte{0xff}, 31)...)
	if got := hex.EncodeToString(ncblRSAWrap(high)); got != refRSAHigh {
		t.Fatalf("rsaWrap(high) 不符：\n got %s\nwant %s", got, refRSAHigh)
	}
}

func TestNCBLPacketMatchesReference(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	uuid := make([]byte, 16)
	for i := range uuid {
		uuid[i] = byte(i)
	}
	compressed, err := base64.StdEncoding.DecodeString(refCompressedBody)
	if err != nil {
		t.Fatal(err)
	}
	meta := []byte(`{"MUSIC_U":"fixture-only"}`)
	body := []byte("1700000000\x01_plv\x01{\"id\":\"123\"}")

	packet, err := ncblEncode(meta, body, ncblParams{
		key: key, uuid: uuid, baseSeq: 100,
		compress: func([]byte) []byte { return compressed },
	})
	if err != nil {
		t.Fatal(err)
	}
	want, _ := base64.StdEncoding.DecodeString(refPacket)
	if !bytes.Equal(packet, want) {
		t.Fatalf("NCBL 包不一致：\n got %x\nwant %x", packet, want)
	}
}

func TestNCBLDecryptRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	if _, err := bytes.NewReader(bytes.Repeat([]byte{7}, 32)).Read(key); err != nil {
		t.Fatal(err)
	}
	uuid := []byte("0123456789abcdef")
	meta := []byte(`{"MUSIC_U":"secret"}`)
	body := []byte("1700000000\x01_pld\x01{\"id\":\"42\",\"time\":25}")

	packet, err := ncblEncode(meta, body, ncblParams{key: key, uuid: uuid, baseSeq: 3})
	if err != nil {
		t.Fatal(err)
	}
	if string(packet[:4]) != "NCBL" || binary.LittleEndian.Uint32(packet[4:8]) != 3 {
		t.Fatalf("头部不对：%x", packet[:8])
	}
	headerLen := int(binary.LittleEndian.Uint16(packet[8:10]))
	if headerLen != 70+4+len(meta) {
		t.Fatalf("headerLen=%d", headerLen)
	}
	nonce := packet[10:22]
	counter := binary.LittleEndian.Uint32(packet[22:26]) >> 2
	wrapped := packet[26:58]

	gotMeta, err := ncblChaCha20(wrapped, counter, nonce, packet[74:headerLen])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotMeta, meta) {
		t.Fatalf("meta 解密不对：%q", gotMeta)
	}

	var compressed []byte
	off := headerLen
	for seq := uint32(3); off < len(packet); seq++ {
		size := int(binary.LittleEndian.Uint16(packet[off : off+2]))
		if got := binary.LittleEndian.Uint32(packet[off+2 : off+6]); got != seq {
			t.Fatalf("帧序号=%d 期望 %d", got, seq)
		}
		plain, err := ncblChaCha20(key, counter, nonce, packet[off+6:off+6+size])
		if err != nil {
			t.Fatal(err)
		}
		compressed = append(compressed, plain...)
		off += 6 + size
	}
	decoded, err := decodeZstdRaw(compressed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, body) {
		t.Fatalf("body 解密/解压不对：%q", decoded)
	}
}

func TestZstdRawFrameRoundTrip(t *testing.T) {
	for _, n := range []int{0, 1, 100, 128 * 1024, 128*1024 + 1, 300000} {
		in := make([]byte, n)
		for i := range in {
			in[i] = byte(i*31 + 7)
		}
		frame := zstdRawFrame(in)
		if !bytes.Equal(frame[:5], []byte{0x28, 0xb5, 0x2f, 0xfd, 0xa0}) {
			t.Fatalf("n=%d 帧头不对", n)
		}
		if got := binary.LittleEndian.Uint32(frame[5:9]); got != uint32(n) {
			t.Fatalf("n=%d content size=%d", n, got)
		}
		out, err := decodeZstdRaw(frame)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if !bytes.Equal(out, in) {
			t.Fatalf("n=%d 往返不一致", n)
		}
	}
}

// decodeZstdRaw 只解 raw block（本项目的帧全是 raw block，够单测用）。
func decodeZstdRaw(frame []byte) ([]byte, error) {
	if len(frame) < 9 || !bytes.Equal(frame[:5], []byte{0x28, 0xb5, 0x2f, 0xfd, 0xa0}) {
		return nil, errors.New("zstd raw frame: 头不合法")
	}
	size := int(binary.LittleEndian.Uint32(frame[5:9]))
	out := make([]byte, 0, size)
	off := 9
	for off+3 <= len(frame) {
		h := uint32(frame[off]) | uint32(frame[off+1])<<8 | uint32(frame[off+2])<<16
		last := h&1 != 0
		blockLen := int(h >> 3)
		off += 3
		if off+blockLen > len(frame) {
			break
		}
		out = append(out, frame[off:off+blockLen]...)
		off += blockLen
		if last {
			break
		}
	}
	return out, nil
}

func TestBuildPlaybackRecord(t *testing.T) {
	rep := PlayReport{SongID: 42, DurationSec: 240, PlayedSec: 30, SourceID: 99, Quality: "exhigh", Completed: false}
	raw := buildPlaybackRecord("_pld", rep, time.Unix(1700000000, 0), "")
	parts := bytes.SplitN(raw, []byte{0x01}, 3)
	if len(parts) != 3 || string(parts[1]) != "_pld" {
		t.Fatalf("记录格式不对：%q", raw)
	}
	var fields map[string]any
	if err := json.Unmarshal(parts[2], &fields); err != nil {
		t.Fatal(err)
	}
	if fields["id"] != "42" || fields["sourceId"] != "99" {
		t.Fatalf("id/sourceId 不对：%v", fields)
	}
	if fields["time"] != float64(30) || fields["realtime"] != float64(30) {
		t.Fatalf("时长不对：%v", fields)
	}
	if fields["end"] != "interrupt" || fields["app_mode"] != float64(1) {
		t.Fatalf("结束字段不对：%v", fields)
	}
	if fields["resource_time"] != float64(240) {
		t.Fatalf("resource_time 不对：%v", fields)
	}

	plv := buildPlaybackRecord("_plv", rep, time.Unix(1700000000, 0), "")
	p2 := bytes.SplitN(plv, []byte{0x01}, 3)
	var f2 map[string]any
	_ = json.Unmarshal(p2[2], &f2)
	if _, ok := f2["time"]; ok {
		t.Fatalf("_plv 不应带 time：%v", f2)
	}
	if f2["app_mode"] != float64(2) {
		t.Fatalf("_plv app_mode 不对：%v", f2)
	}
}
