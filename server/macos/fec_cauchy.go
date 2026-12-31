package main

import (
	"encoding/binary"
	"errors"
	"math"
	"sync"
)

const (
	pulseFecPoly = 0x11d

	// StripeMagic is the wire magic byte for Cauchy-coded 0x53 UDP/QUIC FEC shards.
	StripeMagic byte = 0x53

	// StripeHeaderLen is the aligned 20-byte little-endian 0x53 header:
	//   [0]     magic     = 0x53
	//   [1]     flags     (0x01=isKey, 0x02=parity, 0x04=udpFec, 0x08=multiBlock)
	//   [2]     k         (systematic data shard count, 1..32)
	//   [3]     m         (Cauchy parity shard count, 0..16, k+m <= 32)
	//   [4]     shard_idx (0..k-1 data, k..k+m-1 parity)
	//   [5]     reserved  (blockIdx in low 4 bits, blockCount-1 in high 4 bits when multiBlock)
	//   [6..8]  shard_len (u16 LE)
	//   [8..12] epoch     (u32 LE)
	//   [12..16] frame_id (u32 LE)
	//   [16..20] orig_len (u32 LE, original full wire frame byte length)
	StripeHeaderLen = 20

	StripeFlagIsKey      byte = 0x01
	StripeFlagParity     byte = 0x02
	StripeFlagUDPFEC     byte = 0x04
	StripeFlagMultiBlock byte = 0x08

	StripeMaxShards   = 32
	StripeMaxParity   = 16
	StripeMaxShardLen = 65535

	// UDPFECMaxPacketBytes guarantees every 0x53 QUIC/UDP datagram fits inside a single
	// IPv4/IPv6/QUIC MTU without IP fragmentation.
	UDPFECMaxPacketBytes = 1150

	// UDPFECMaxShardPayload is the max payload bytes after the 20-byte 0x53 header (1130 B).
	UDPFECMaxShardPayload = UDPFECMaxPacketBytes - StripeHeaderLen

	// UDPFECAlignedShardMax is the 16-byte SIMD-aligned target shard payload (20 + 1120 = 1140 <= 1150 B).
	UDPFECAlignedShardMax = 1120

	// UDPFECDefaultLossRate is the initial adaptive parity loss estimate (5%).
	UDPFECDefaultLossRate = 0.05

	// UDPFECMaxBlocks is the max multi-block FEC stripe count encodable in the 4-bit header nibble.
	UDPFECMaxBlocks = 16
)

var (
	gfExp      [512]byte
	gfLog      [256]byte
	gfMulTable [256][256]byte
)

func init() {
	x := 1
	for i := range 255 {
		gfExp[i] = byte(x)
		gfExp[i+255] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if (x & 0x100) != 0 {
			x ^= pulseFecPoly
		}
	}
	gfExp[510] = gfExp[0]
	gfExp[511] = gfExp[1]

	for a := 1; a < 256; a++ {
		logA := int(gfLog[a])
		for b := 1; b < 256; b++ {
			gfMulTable[a][b] = gfExp[logA+int(gfLog[b])]
		}
	}
}

func gfMul(a, b byte) byte {
	return gfMulTable[a][b]
}

func gfInv(a byte) byte {
	if a == 0 {
		return 0
	}
	return gfExp[255-int(gfLog[a])]
}

// cauchyStripeCoeff matches pulse.fec.wasm / pulse.transport.cauchy_sliding_coeff(r, c) bit-for-bit:
//   - Row points x_r = r & 63 in [0..63]
//   - Col points y_c = 64 + (c % 192) in [64..255]
// Row 0 evaluates identically to 1 (pure XOR fast path); every square submatrix is MDS invertible.
func cauchyStripeCoeff(r, c byte) byte {
	xj := r & 63
	if xj == 0 {
		return 1
	}
	yi := byte(64 + (int(c) % 192))
	return gfMulTable[yi][gfInv(xj^yi)]
}

func gfMulAdd(dst, src []byte, coeff byte) {
	if coeff == 0 || len(src) == 0 {
		return
	}
	n := min(len(dst), len(src))
	if coeff == 1 {
		i := 0
		for ; i+8 <= n; i += 8 {
			dst[i+0] ^= src[i+0]
			dst[i+1] ^= src[i+1]
			dst[i+2] ^= src[i+2]
			dst[i+3] ^= src[i+3]
			dst[i+4] ^= src[i+4]
			dst[i+5] ^= src[i+5]
			dst[i+6] ^= src[i+6]
			dst[i+7] ^= src[i+7]
		}
		for ; i < n; i++ {
			dst[i] ^= src[i]
		}
		return
	}
	tbl := &gfMulTable[coeff]
	i := 0
	for ; i+8 <= n; i += 8 {
		dst[i+0] ^= tbl[src[i+0]]
		dst[i+1] ^= tbl[src[i+1]]
		dst[i+2] ^= tbl[src[i+2]]
		dst[i+3] ^= tbl[src[i+3]]
		dst[i+4] ^= tbl[src[i+4]]
		dst[i+5] ^= tbl[src[i+5]]
		dst[i+6] ^= tbl[src[i+6]]
		dst[i+7] ^= tbl[src[i+7]]
	}
	for ; i < n; i++ {
		dst[i] ^= tbl[src[i]]
	}
}

// StripeShardHeader is the 20-byte aligned little-endian header carried by every 0x53 shard.
type StripeShardHeader struct {
	Magic    byte
	Flags    byte
	K        uint8
	M        uint8
	ShardIdx uint8
	Reserved uint8
	ShardLen uint16
	Epoch    uint32
	FrameID  uint32
	OrigLen  uint32
}

// MakeStripeReserved packs block index (0..15) and total block count (1..16) into the reserved byte.
func MakeStripeReserved(blockIdx, blockCount int) byte {
	if blockCount <= 1 {
		return 0
	}
	return byte(((blockCount-1)&0x0f)<<4 | (blockIdx & 0x0f))
}

func (h StripeShardHeader) BlockIdx() int {
	if (h.Flags & StripeFlagMultiBlock) == 0 {
		return 0
	}
	return int(h.Reserved & 0x0f)
}

func (h StripeShardHeader) BlockCount() int {
	if (h.Flags & StripeFlagMultiBlock) == 0 {
		return 1
	}
	return int((h.Reserved>>4)&0x0f) + 1
}

// EncodeStripeHeader packs a 20-byte 0x53 stripe shard header into dst.
func EncodeStripeHeader(dst []byte, hdr StripeShardHeader) error {
	if len(dst) < StripeHeaderLen {
		return errors.New("v8-fec: header buffer too small")
	}
	dst[0] = StripeMagic
	dst[1] = hdr.Flags
	dst[2] = hdr.K
	dst[3] = hdr.M
	dst[4] = hdr.ShardIdx
	dst[5] = hdr.Reserved
	binary.LittleEndian.PutUint16(dst[6:8], hdr.ShardLen)
	binary.LittleEndian.PutUint32(dst[8:12], hdr.Epoch)
	binary.LittleEndian.PutUint32(dst[12:16], hdr.FrameID)
	binary.LittleEndian.PutUint32(dst[16:20], hdr.OrigLen)
	return nil
}

// DecodeStripeHeader parses a 20-byte 0x53 shard packet and returns its header and payload slice.
func DecodeStripeHeader(pkt []byte) (StripeShardHeader, []byte, error) {
	if len(pkt) < StripeHeaderLen {
		return StripeShardHeader{}, nil, errors.New("v8-fec: truncated 0x53 shard")
	}
	if pkt[0] != StripeMagic {
		return StripeShardHeader{}, nil, errors.New("v8-fec: invalid 0x53 magic")
	}
	hdr := StripeShardHeader{
		Magic:    pkt[0],
		Flags:    pkt[1],
		K:        pkt[2],
		M:        pkt[3],
		ShardIdx: pkt[4],
		Reserved: pkt[5],
		ShardLen: binary.LittleEndian.Uint16(pkt[6:8]),
		Epoch:    binary.LittleEndian.Uint32(pkt[8:12]),
		FrameID:  binary.LittleEndian.Uint32(pkt[12:16]),
		OrigLen:  binary.LittleEndian.Uint32(pkt[16:20]),
	}
	total := int(hdr.K) + int(hdr.M)
	if hdr.K == 0 || int(hdr.M) > StripeMaxParity || total > StripeMaxShards || int(hdr.ShardIdx) >= total {
		return StripeShardHeader{}, nil, errors.New("v8-fec: invalid k/m/shard_idx")
	}
	need := StripeHeaderLen + int(hdr.ShardLen)
	if len(pkt) < need || hdr.ShardLen == 0 {
		return StripeShardHeader{}, nil, errors.New("v8-fec: shard payload truncated")
	}
	return hdr, pkt[StripeHeaderLen:need], nil
}

// CauchyEncodeParity computes m GF(2^8) Cauchy parity shards of shardLen = ceil(len(data)/k)
// bytes from data (with implicit trailing zero-padding on the final shard).
// Matches `pulse_cauchy_encode_parity` in `web/pulse-fec.wasm` bit-for-bit.
func CauchyEncodeParity(data []byte, k, m int) ([]byte, int, error) {
	if len(data) == 0 {
		return nil, 0, errors.New("v8-fec: empty data")
	}
	if k <= 0 || m < 0 || m > StripeMaxParity || k+m > StripeMaxShards {
		return nil, 0, errors.New("v8-fec: invalid k/m")
	}
	shardLen := (len(data) + k - 1) / k
	if m == 0 {
		return nil, shardLen, nil
	}
	parity := make([]byte, m*shardLen)
	dlen := len(data)
	for r := range m {
		pDst := parity[r*shardLen : (r+1)*shardLen]
		for c := range k {
			dStart := c * shardLen
			if dStart >= dlen {
				break
			}
			dEnd := min(dStart+shardLen, dlen)
			copyLen := dEnd - dStart
			coeff := cauchyStripeCoeff(byte(r), byte(c))
			gfMulAdd(pDst[:copyLen], data[dStart:dEnd], coeff)
		}
	}
	return parity, shardLen, nil
}

func gfInvertSmall(a []byte, e int) ([]byte, error) {
	if e <= 0 || e > StripeMaxParity || len(a) < e*e {
		return nil, errors.New("v8-fec: invalid matrix dimension")
	}
	const stride = 32
	var aug [StripeMaxParity * stride]byte
	for r := range e {
		rowOff := r * stride
		for c := range e {
			aug[rowOff+c] = a[r*e+c]
		}
		aug[rowOff+e+r] = 1
	}
	width := 2 * e
	for col := range e {
		piv := col
		for piv < e && aug[piv*stride+col] == 0 {
			piv++
		}
		if piv == e {
			return nil, errors.New("v8-fec: singular matrix")
		}
		if piv != col {
			cOff := col * stride
			pOff := piv * stride
			for j := range width {
				aug[cOff+j], aug[pOff+j] = aug[pOff+j], aug[cOff+j]
			}
		}
		cOff := col * stride
		invP := gfInv(aug[cOff+col])
		for j := range width {
			aug[cOff+j] = gfMul(aug[cOff+j], invP)
		}
		for r := range e {
			if r == col {
				continue
			}
			rOff := r * stride
			f := aug[rOff+col]
			if f == 0 {
				continue
			}
			for j := range width {
				aug[rOff+j] ^= gfMul(f, aug[cOff+j])
			}
		}
	}
	invOut := make([]byte, e*e)
	for r := range e {
		rowOff := r * stride
		for c := range e {
			invOut[r*e+c] = aug[rowOff+e+c]
		}
	}
	return invOut, nil
}

// CauchyRecover reconstructs all k original systematic data shards (k*shardLen bytes) from
// shards[(k+m)*shardLen] using bitmask presentMask (bits 0..k-1 data, bits k..k+m-1 parity).
// Matches `pulse_cauchy_recover` in `web/pulse-fec.wasm` bit-for-bit.
func CauchyRecover(shards []byte, presentMask uint32, shardLen, k, m int) ([]byte, error) {
	if k <= 0 || m < 0 || m > StripeMaxParity || k+m > StripeMaxShards || shardLen <= 0 {
		return nil, errors.New("v8-fec: invalid recovery parameters")
	}
	if len(shards) < (k+m)*shardLen {
		return nil, errors.New("v8-fec: shards buffer too small")
	}

	out := make([]byte, k*shardLen)
	var lost [StripeMaxParity]byte
	var pres [StripeMaxShards]byte
	var usedP [StripeMaxParity]byte
	eCnt := 0
	pCnt := 0

	for c := range k {
		if (presentMask & (1 << uint(c))) != 0 {
			off := c * shardLen
			copy(out[off:off+shardLen], shards[off:off+shardLen])
			pres[pCnt] = byte(c)
			pCnt++
		} else {
			if eCnt >= StripeMaxParity {
				return nil, errors.New("v8-fec: too many erasures")
			}
			lost[eCnt] = byte(c)
			eCnt++
		}
	}
	if eCnt == 0 {
		return out, nil
	}

	upCnt := 0
	for r := range m {
		if (presentMask&(1<<uint(k+r))) != 0 && upCnt < eCnt {
			usedP[upCnt] = byte(r)
			upCnt++
		}
	}
	if upCnt < eCnt {
		return nil, errors.New("v8-fec: insufficient shards for recovery")
	}

	if eCnt == 1 && usedP[0] == 0 {
		dOff := int(lost[0]) * shardLen
		pOff := k * shardLen
		copy(out[dOff:dOff+shardLen], shards[pOff:pOff+shardLen])
		for j := range pCnt {
			sOff := int(pres[j]) * shardLen
			gfMulAdd(out[dOff:dOff+shardLen], shards[sOff:sOff+shardLen], 1)
		}
		return out, nil
	}

	aMat := make([]byte, eCnt*eCnt)
	for r := range eCnt {
		for c := range eCnt {
			aMat[r*eCnt+c] = cauchyStripeCoeff(usedP[r], lost[c])
		}
	}
	aInv, err := gfInvertSmall(aMat, eCnt)
	if err != nil {
		return nil, err
	}

	for b := range eCnt {
		dOff := int(lost[b]) * shardLen
		dst := out[dOff : dOff+shardLen]
		clear(dst)
		for a := range eCnt {
			coeff := aInv[b*eCnt+a]
			pOff := (k + int(usedP[a])) * shardLen
			gfMulAdd(dst, shards[pOff:pOff+shardLen], coeff)
		}
		for j := range pCnt {
			var acc byte
			for a := range eCnt {
				acc ^= gfMul(aInv[b*eCnt+a], cauchyStripeCoeff(usedP[a], pres[j]))
			}
			sOff := int(pres[j]) * shardLen
			gfMulAdd(dst, shards[sOff:sOff+shardLen], acc)
		}
	}
	return out, nil
}

// AdaptiveParityCount computes m = max(1, ceil(k * lossRate)), clamped to valid Cauchy limits
// (`1 <= m <= 16` and `k + m <= 32`).
func AdaptiveParityCount(k int, lossRate float64) int {
	if k <= 0 {
		return 1
	}
	if lossRate < 0 {
		lossRate = 0
	}
	if lossRate > 1.0 {
		lossRate = 1.0
	}
	m := max(1, int(math.Ceil(float64(k)*lossRate)))
	maxM := min(StripeMaxParity, StripeMaxShards-k)
	if maxM < 1 {
		maxM = 1
	}
	if m > maxM {
		m = maxM
	}
	return m
}

// ParityRatioForChannelLoss converts a packet loss rate p into the MDS parity ratio p/(1-p)
// required so losing fraction p of (k + m) transmitted datagrams still leaves >= k shards.
func ParityRatioForChannelLoss(lossRate float64) float64 {
	if math.IsNaN(lossRate) || lossRate <= 0 {
		return 0
	}
	if lossRate >= 0.5 {
		return 1.0
	}
	return lossRate / (1.0 - lossRate)
}

func maxUDPFECDataShardsPerBlock(lossRate float64) int {
	best := 1
	for k := 1; k <= 24; k++ {
		m := AdaptiveParityCount(k, lossRate)
		if k+m <= StripeMaxShards && m <= StripeMaxParity {
			best = k
		}
	}
	return best
}

// EncodeStripeShards encodes rawWire into k systematic + m GF(2^8) Cauchy parity 0x53 packets.
func EncodeStripeShards(
	rawWire []byte,
	epoch uint32,
	frameID uint32,
	isKey bool,
	k int,
	m int,
	extraFlags byte,
) ([][]byte, error) {
	return encodeStripeBlockShards(rawWire, epoch, frameID, uint32(len(rawWire)), isKey, k, m, 0, 1, extraFlags)
}

func encodeStripeBlockShards(
	blockData []byte,
	epoch uint32,
	frameID uint32,
	origFrameLen uint32,
	isKey bool,
	k int,
	m int,
	blockIdx int,
	blockCount int,
	extraFlags byte,
) ([][]byte, error) {
	parity, shardLen, err := CauchyEncodeParity(blockData, k, m)
	if err != nil {
		return nil, err
	}
	if shardLen > StripeMaxShardLen {
		return nil, errors.New("v8-fec: shard_len exceeds uint16 limit (65535)")
	}

	baseFlags := extraFlags
	if isKey {
		baseFlags |= StripeFlagIsKey
	}
	if blockCount > 1 {
		baseFlags |= StripeFlagMultiBlock
	}
	reserved := MakeStripeReserved(blockIdx, blockCount)

	total := k + m
	pkts := make([][]byte, total)
	dlen := len(blockData)

	for idx := range total {
		flags := baseFlags
		if idx >= k {
			flags |= StripeFlagParity
		}
		pkt := make([]byte, StripeHeaderLen+shardLen)
		hdr := StripeShardHeader{
			Magic:    StripeMagic,
			Flags:    flags,
			K:        uint8(k),
			M:        uint8(m),
			ShardIdx: uint8(idx),
			Reserved: reserved,
			ShardLen: uint16(shardLen),
			Epoch:    epoch,
			FrameID:  frameID,
			OrigLen:  origFrameLen,
		}
		if err := EncodeStripeHeader(pkt[:StripeHeaderLen], hdr); err != nil {
			return nil, err
		}
		if idx < k {
			dStart := idx * shardLen
			if dStart < dlen {
				dEnd := min(dStart+shardLen, dlen)
				copy(pkt[StripeHeaderLen:StripeHeaderLen+(dEnd-dStart)], blockData[dStart:dEnd])
			}
		} else {
			pOff := (idx - k) * shardLen
			copy(pkt[StripeHeaderLen:], parity[pOff:pOff+shardLen])
		}
		pkts[idx] = pkt
	}
	return pkts, nil
}

// ChunkUDPFECFrame packetizes rawWire (e.g. a 0x06 H.264 4:4:4 frame) into MTU-safe (<= 1150 B)
// 0x53 Cauchy-coded UDP/QUIC datagrams: k systematic data shards + m parity shards.
// Large keyframes automatically stripe across up to 16 independent Cauchy blocks while keeping
// every datagram <= 1150 bytes.
func ChunkUDPFECFrame(
	rawWire []byte,
	epoch uint32,
	frameID uint32,
	isKey bool,
	lossRate float64,
) ([][]byte, error) {
	totalLen := len(rawWire)
	if totalLen == 0 {
		return [][]byte{}, nil
	}
	if lossRate < 0 {
		lossRate = 0
	}
	if lossRate > 1.0 {
		lossRate = 1.0
	}

	maxK := maxUDPFECDataShardsPerBlock(lossRate)
	maxBlockBytes := maxK * UDPFECAlignedShardMax
	blockCount := (totalLen + maxBlockBytes - 1) / maxBlockBytes
	if blockCount > UDPFECMaxBlocks {
		return nil, errors.New("v8-fec: frame exceeds max UDP FEC capacity")
	}

	allPkts := make([][]byte, 0, blockCount*(maxK+4))
	for b := range blockCount {
		start := b * maxBlockBytes
		end := min(start+maxBlockBytes, totalLen)
		blockSlice := rawWire[start:end]

		k := (len(blockSlice) + UDPFECAlignedShardMax - 1) / UDPFECAlignedShardMax
		if k < 1 {
			k = 1
		}
		if k > maxK {
			k = maxK
		}
		m := AdaptiveParityCount(k, lossRate)
		pkts, err := encodeStripeBlockShards(
			blockSlice,
			epoch,
			frameID,
			uint32(totalLen),
			isKey,
			k,
			m,
			b,
			blockCount,
			StripeFlagUDPFEC,
		)
		if err != nil {
			return nil, err
		}
		allPkts = append(allPkts, pkts...)
	}
	return allPkts, nil
}

type stripeFrameKey struct {
	epoch   uint32
	frameID uint32
}

type stripeBlockBuf struct {
	k           int
	m           int
	shardLen    int
	presentMask uint32
	presentCnt  int
	shardsFlat  []byte
	done        bool
	recovered   []byte
}

type stripeFrameBuf struct {
	epoch      uint32
	frameID    uint32
	origLen    int
	isKey      bool
	blockCount int
	blocksDone int
	usedFEC    bool
	blocks     []*stripeBlockBuf
}

// StripeReassemblerStats reports reassembly, FEC recovery, and stale-drop counters.
type StripeReassemblerStats struct {
	FramesCompleted    uint64
	FramesDirect       uint64
	FECRecoveredFrames uint64
	StaleDroppedFrames uint64
	StaleDroppedShards uint64
	ShardsReceived     uint64
}

// StripeReassembler reconstructs 0x53 Cauchy-coded QUIC/UDP frames, immediately dropping stale
// incomplete older frames whenever a newer frame completes.
type StripeReassembler struct {
	mu                sync.Mutex
	hasCompleted      bool
	completedEpoch    uint32
	highestCompletedF uint32
	inflight          map[stripeFrameKey]*stripeFrameBuf
	stats             StripeReassemblerStats
}

func NewStripeReassembler() *StripeReassembler {
	return &StripeReassembler{
		inflight: make(map[stripeFrameKey]*stripeFrameBuf, 16),
	}
}

func (r *StripeReassembler) Stats() StripeReassemblerStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

// Ingest processes one 0x53 shard packet (or passes through a raw 0x06 frame).
// Returns (rawFrame, hdr, true, nil) when a complete frame is assembled or recovered.
func (r *StripeReassembler) Ingest(pkt []byte) ([]byte, StripeShardHeader, bool, error) {
	if len(pkt) == 0 {
		return nil, StripeShardHeader{}, false, errors.New("v8-fec: empty packet")
	}
	if pkt[0] == WireMagicV8 {
		out := make([]byte, len(pkt))
		copy(out, pkt)
		return out, StripeShardHeader{OrigLen: uint32(len(pkt))}, true, nil
	}
	hdr, payload, err := DecodeStripeHeader(pkt)
	if err != nil {
		return nil, StripeShardHeader{}, false, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.ShardsReceived++

	if r.hasCompleted {
		if hdr.Epoch < r.completedEpoch {
			r.stats.StaleDroppedShards++
			return nil, hdr, false, nil
		}
		if hdr.Epoch == r.completedEpoch && int32(hdr.FrameID-r.highestCompletedF) <= 0 {
			r.stats.StaleDroppedShards++
			return nil, hdr, false, nil
		}
	}

	key := stripeFrameKey{epoch: hdr.Epoch, frameID: hdr.FrameID}
	fb := r.inflight[key]
	blockCount := hdr.BlockCount()
	blockIdx := hdr.BlockIdx()
	if blockIdx >= blockCount {
		return nil, hdr, false, errors.New("v8-fec: invalid block index")
	}

	if fb == nil {
		if len(r.inflight) >= 32 {
			r.evictOldestLocked()
		}
		fb = &stripeFrameBuf{
			epoch:      hdr.Epoch,
			frameID:    hdr.FrameID,
			origLen:    int(hdr.OrigLen),
			isKey:      (hdr.Flags & StripeFlagIsKey) != 0,
			blockCount: blockCount,
			blocks:     make([]*stripeBlockBuf, blockCount),
		}
		r.inflight[key] = fb
	}
	if blockCount != fb.blockCount {
		return nil, hdr, false, errors.New("v8-fec: mismatched block count")
	}

	bb := fb.blocks[blockIdx]
	if bb == nil {
		totalShards := int(hdr.K) + int(hdr.M)
		bb = &stripeBlockBuf{
			k:          int(hdr.K),
			m:          int(hdr.M),
			shardLen:   int(hdr.ShardLen),
			shardsFlat: make([]byte, totalShards*int(hdr.ShardLen)),
		}
		fb.blocks[blockIdx] = bb
	}
	if bb.done {
		return nil, hdr, false, nil
	}
	if bb.k != int(hdr.K) || bb.m != int(hdr.M) || bb.shardLen != int(hdr.ShardLen) {
		return nil, hdr, false, errors.New("v8-fec: mismatched shard geometry")
	}

	bit := uint32(1) << uint(hdr.ShardIdx)
	if (bb.presentMask & bit) != 0 {
		return nil, hdr, false, nil
	}
	off := int(hdr.ShardIdx) * bb.shardLen
	copy(bb.shardsFlat[off:off+bb.shardLen], payload)
	bb.presentMask |= bit
	bb.presentCnt++

	if bb.presentCnt < bb.k {
		return nil, hdr, false, nil
	}

	dataMask := uint32(0xffffffff)
	if bb.k < 32 {
		dataMask = (uint32(1) << uint(bb.k)) - 1
	}
	if (bb.presentMask & dataMask) != dataMask {
		fb.usedFEC = true
	}
	rec, err := CauchyRecover(bb.shardsFlat, bb.presentMask, bb.shardLen, bb.k, bb.m)
	if err != nil {
		return nil, hdr, false, err
	}
	bb.done = true
	bb.recovered = rec
	bb.shardsFlat = nil
	fb.blocksDone++

	if fb.blocksDone < fb.blockCount {
		return nil, hdr, false, nil
	}

	out := make([]byte, fb.origLen)
	written := 0
	for _, b := range fb.blocks {
		if written >= fb.origLen {
			break
		}
		take := min(len(b.recovered), fb.origLen-written)
		copy(out[written:written+take], b.recovered[:take])
		written += take
	}
	delete(r.inflight, key)

	r.stats.FramesCompleted++
	if fb.usedFEC {
		r.stats.FECRecoveredFrames++
	} else {
		r.stats.FramesDirect++
	}

	if !r.hasCompleted || fb.epoch > r.completedEpoch ||
		(fb.epoch == r.completedEpoch && int32(fb.frameID-r.highestCompletedF) > 0) {
		r.hasCompleted = true
		r.completedEpoch = fb.epoch
		r.highestCompletedF = fb.frameID
	}
	for kOld, oldFB := range r.inflight {
		if oldFB.epoch < r.completedEpoch ||
			(oldFB.epoch == r.completedEpoch && int32(oldFB.frameID-r.highestCompletedF) <= 0) {
			delete(r.inflight, kOld)
			r.stats.StaleDroppedFrames++
		}
	}

	return out, hdr, true, nil
}

func (r *StripeReassembler) evictOldestLocked() {
	var oldestKey stripeFrameKey
	first := true
	for k := range r.inflight {
		if first || k.epoch < oldestKey.epoch ||
			(k.epoch == oldestKey.epoch && int32(k.frameID-oldestKey.frameID) < 0) {
			oldestKey = k
			first = false
		}
	}
	if !first {
		delete(r.inflight, oldestKey)
		r.stats.StaleDroppedFrames++
	}
}
