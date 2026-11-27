package netease

// NCBL v3 播放日志容器（clientlog3 上传格式）。
//
// 协议来自网易云桌面客户端的 clientlog 上报，格式逆向自
// NeteaseCloudMusicApiEnhanced/api-enhanced util/ncbl.js（MIT）与
// chaunsin/netease-cloud-music pkg/crypto/ncbl.go（MIT）；
// 这里只保留我们真正用到的部分。
//
// 结构（小端）：
//
//	header (70)  "NCBL" | version=3 | headerLen(u16) | uuid(16) | rsaWrappedKey(32)
//	             | baseSeq(u32) | lastSeq(u32) | trailingLen(u32)
//	metaBlock    type=0x4343(u16) | len(u16) | ChaCha20(wrappedKey, uuid) 密文
//	frames[]     len(u16) | seq(u32) | ChaCha20(key, uuid) 密文（每帧同一 counter）
//
// body 先做 zstd 帧再切帧。注意：这里**不引入 zstd 库**——播放日志只有几百字节，
// 用合法的 raw block zstd 帧（不压缩）就够了，Coda 2026-10 的实测也是这么做的
// （clientlog3 会正常解析，省掉一个 2MB 级依赖）。
//
// 安全提醒：包裹后的密钥和 meta 里都含 MUSIC_U，任何日志都不要打印这段字节。

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"golang.org/x/crypto/chacha20"
)

const (
	ncblMagic           = "NCBL"
	ncblVersion         = 3
	ncblHeaderFixedLen  = 70
	ncblMetaBlockType   = 0x4343
	ncblDefaultMaxFrame = 0x8000
	ncblKeySize         = chacha20.KeySize
	ncblUUIDSize        = 16
	ncblNonceSize       = chacha20.NonceSize
)

// 网易 NCBL 用的 256 位 RSA 模数（已被因式分解，私钥可导出）。
var (
	ncblRSAModulus, _ = new(big.Int).SetString(
		"fd90bd466ff9bc8a3fec2fbcf263b90d5c564879fa5d7aab89b31c1d5cb4139d", 16)
	ncblRSAExponent = big.NewInt(65537)
)

var errNCBLMetadataTooLarge = errors.New("ncbl: metadata too large")

// ncblParams 给单测留出固定熵的入口；生产一律用随机值。
type ncblParams struct {
	key      []byte // 32 字节，缺省随机
	uuid     []byte // 16 字节，缺省随机
	baseSeq  uint32 // 缺省随机 u16
	compress func([]byte) []byte
}

func ncblEncode(meta, body []byte, p ncblParams) ([]byte, error) {
	if len(meta) > 0xffff-ncblHeaderFixedLen-4 {
		return nil, errNCBLMetadataTooLarge
	}
	compress := p.compress
	if compress == nil {
		compress = zstdRawFrame
	}

	key := p.key
	if len(key) == 0 {
		key = make([]byte, ncblKeySize)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("ncbl: random key: %w", err)
		}
	}
	if len(key) != ncblKeySize {
		return nil, fmt.Errorf("ncbl: key must be %d bytes", ncblKeySize)
	}
	key = append([]byte(nil), key...)
	// 协议要求首字节不超过 0xa2（否则 big.Int 超过 256 位）。
	if key[0] >= 0xa3 {
		key[0] = 0xa2
	}

	uuid := p.uuid
	if len(uuid) == 0 {
		uuid = make([]byte, ncblUUIDSize)
		if _, err := rand.Read(uuid); err != nil {
			return nil, fmt.Errorf("ncbl: random uuid: %w", err)
		}
		uuid[6] = uuid[6]&0x0f | 0x40
		uuid[8] = uuid[8]&0x3f | 0x80
	}
	if len(uuid) != ncblUUIDSize {
		return nil, fmt.Errorf("ncbl: uuid must be %d bytes", ncblUUIDSize)
	}

	baseSeq := p.baseSeq
	if baseSeq == 0 {
		var b [2]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, fmt.Errorf("ncbl: random sequence: %w", err)
		}
		baseSeq = uint32(binary.LittleEndian.Uint16(b[:]))
	}

	nonce := uuid[:ncblNonceSize]
	counter := binary.LittleEndian.Uint32(uuid[12:16]) >> 2

	wrapped := ncblRSAWrap(key)
	metaCipher, err := ncblChaCha20(wrapped, counter, nonce, meta)
	if err != nil {
		return nil, err
	}

	compressed := compress(body)
	frames := make([]byte, 0, len(compressed)+len(compressed)/ncblDefaultMaxFrame*6+6)
	seq := baseSeq
	count := uint32(0)
	for off := 0; ; off += ncblDefaultMaxFrame {
		end := off + ncblDefaultMaxFrame
		if end > len(compressed) {
			end = len(compressed)
		}
		chunk := compressed[off:end]
		cipherText, err := ncblChaCha20(key, counter, nonce, chunk)
		if err != nil {
			return nil, err
		}
		var head [6]byte
		binary.LittleEndian.PutUint16(head[0:2], uint16(len(cipherText)))
		binary.LittleEndian.PutUint32(head[2:6], seq)
		frames = append(frames, head[:]...)
		frames = append(frames, cipherText...)
		count++
		seq++
		if end >= len(compressed) {
			break
		}
	}

	headerLen := ncblHeaderFixedLen + 4 + len(metaCipher)
	if headerLen > 0xffff {
		return nil, errNCBLMetadataTooLarge
	}
	out := make([]byte, headerLen+len(frames))
	copy(out[0:4], ncblMagic)
	binary.LittleEndian.PutUint32(out[4:8], ncblVersion)
	binary.LittleEndian.PutUint16(out[8:10], uint16(headerLen))
	copy(out[10:26], uuid)
	copy(out[26:58], wrapped)
	binary.LittleEndian.PutUint32(out[58:62], baseSeq)
	binary.LittleEndian.PutUint32(out[62:66], baseSeq+count-1)
	binary.LittleEndian.PutUint32(out[66:70], uint32(len(frames)))
	binary.LittleEndian.PutUint16(out[70:72], ncblMetaBlockType)
	binary.LittleEndian.PutUint16(out[72:74], uint16(len(metaCipher)))
	copy(out[74:], metaCipher)
	copy(out[headerLen:], frames)
	return out, nil
}

func ncblRSAWrap(key []byte) []byte {
	v := new(big.Int).SetBytes(key)
	v.Exp(v, ncblRSAExponent, ncblRSAModulus)
	return v.FillBytes(make([]byte, ncblKeySize))
}

func ncblChaCha20(key []byte, counter uint32, nonce, plaintext []byte) ([]byte, error) {
	stream, err := chacha20.NewUnauthenticatedCipher(key, nonce)
	if err != nil {
		return nil, fmt.Errorf("ncbl: chacha20: %w", err)
	}
	stream.SetCounter(counter)
	out := make([]byte, len(plaintext))
	stream.XORKeyStream(out, plaintext)
	return out, nil
}

// zstdRawFrame 生成一个合法的 Zstandard 帧，全部使用 raw block。
//
// 描述符 0xa0：单段（single segment）、4 字节 content size、无字典、无校验和。
// 每个 block 头 3 字节小端：(size<<3) | (last?1:0) | (type<<1)，type=0 即 raw。
func zstdRawFrame(data []byte) []byte {
	const maxBlock = 128 * 1024
	out := make([]byte, 0, 9+len(data)+3*(len(data)/maxBlock+1))
	out = append(out, 0x28, 0xb5, 0x2f, 0xfd, 0xa0)
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], uint32(len(data)))
	out = append(out, size[:]...)
	for off := 0; ; {
		n := len(data) - off
		if n > maxBlock {
			n = maxBlock
		}
		last := off+n == len(data)
		block := uint32(n)<<3 | 0<<1
		if last {
			block |= 1
		}
		out = append(out, byte(block), byte(block>>8), byte(block>>16))
		out = append(out, data[off:off+n]...)
		off += n
		if last {
			break
		}
	}
	return out
}
