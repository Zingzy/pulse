package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

// Compile-time checks proving existing v8 types satisfy our decoupled transport interfaces directly.
var (
	_ V8TransportHost  = (*V8Broadcaster)(nil)
	_ V8InputSink      = (*XInputInjector)(nil)
	_ V8TextSource     = (*XWatcher)(nil)
	_ V8SemanticTarget = (*SemanticBridge)(nil)
)

func makeRandomV8WireFrame(rng *rand.Rand, epoch, fid uint32, isKey bool, bodyLen int) []byte {
	flags := FlagV8Is444
	if isKey {
		flags |= FlagV8IsKey
	}
	body := make([]byte, bodyLen)
	if bodyLen >= 5 {
		body[0], body[1], body[2], body[3] = 0x00, 0x00, 0x00, 0x01
		if isKey {
			body[4] = 0x65 // IDR slice NAL
		} else {
			body[4] = 0x41 // non-IDR slice NAL
		}
		for i := 5; i < bodyLen; i++ {
			body[i] = byte(rng.Intn(256))
		}
	}
	hdr := V8FrameHeader{
		Magic:       WireMagicV8,
		Flags:       flags,
		Width:       1920,
		Height:      1080,
		Epoch:       epoch,
		FrameID:     fid,
		ServerPtsUs: uint64(fid) * 16667,
		GrabConvUs:  820,
		EncUs:       2450,
		CRFQ4:       EncodeCRFQ4(18.0),
	}
	return EncodeV8Frame(hdr, body)
}

func TestV8Pacer_ImmediateTinyFramesAndMultiPacketSpread(t *testing.T) {
	p := NewPacketPacer(PacerConfig{
		FPS:                     60,
		TargetSpread:            4500 * time.Microsecond,
		ImmediateBurstThreshold: 2,
		InitialBitrateBps:       25_000_000,
	})
	defer p.Close()

	if got := p.ComputeSpread(1, 512); got != 0 {
		t.Fatalf("1-packet spread = %v, want 0", got)
	}
	if got := p.ComputeSpread(2, 1800); got != 0 {
		t.Fatalf("2-packet spread = %v, want 0", got)
	}

	tiny1 := [][]byte{make([]byte, 400)}
	tiny2 := [][]byte{make([]byte, 900), make([]byte, 900)}

	t0 := time.Now()
	var sentTiny int
	sendNoop := func(_ []byte) error {
		sentTiny++
		return nil
	}
	if n, err := p.PaceBurst(context.Background(), tiny1, sendNoop); err != nil || n != 1 {
		t.Fatalf("tiny1 PaceBurst = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := p.PaceBurst(context.Background(), tiny2, sendNoop); err != nil || n != 2 {
		t.Fatalf("tiny2 PaceBurst = (%d, %v), want (2, nil)", n, err)
	}
	if elapsed := time.Since(t0); elapsed > 2*time.Millisecond {
		t.Fatalf("tiny frames should send immediately with 0 ms delay, took %v", elapsed)
	}

	burst15 := make([][]byte, 15)
	for i := range burst15 {
		burst15[i] = make([]byte, 1140)
	}
	expectedSpread := p.ComputeSpread(len(burst15), 15*1140)
	if expectedSpread < 3*time.Millisecond || expectedSpread > 6*time.Millisecond {
		t.Fatalf("15-packet 60fps spread = %v, want in [3ms, 6ms]", expectedSpread)
	}

	timestamps := make([]time.Time, 0, len(burst15))
	n, err := p.PaceBurst(context.Background(), burst15, func(_ []byte) error {
		timestamps = append(timestamps, time.Now())
		return nil
	})
	if err != nil || n != 15 {
		t.Fatalf("burst15 PaceBurst = (%d, %v), want (15, nil)", n, err)
	}
	actualSpan := timestamps[len(timestamps)-1].Sub(timestamps[0])
	if actualSpan < 2500*time.Microsecond {
		t.Fatalf("15-packet burst dumped too fast (%v); pacing failed to smooth microburst", actualSpan)
	}

	st := p.Stats()
	if st.PacedPackets != 18 || st.ImmediatePackets != 3 || st.SpreadBursts != 1 || st.BurstDropsAvoided != 13 {
		t.Fatalf("unexpected pacer stats: %+v", st)
	}

	p120 := NewPacketPacer(PacerConfig{FPS: 120, TargetSpread: 6 * time.Millisecond})
	defer p120.Close()
	if s120 := p120.ComputeSpread(15, 15*1140); s120 > 3750*time.Microsecond {
		t.Fatalf("120fps spread = %v, exceeds frameInterval*0.45 (3.75ms)", s120)
	}

	pAlloc := NewPacketPacer(PacerConfig{
		FPS:               60,
		TargetSpread:      1 * time.Millisecond,
		MinSpread:         200 * time.Microsecond,
		InitialBitrateBps: 80_000_000,
	})
	defer pAlloc.Close()
	bgCtx := context.Background()
	zeroSend := func(_ []byte) error { return nil }
	small2 := [][]byte{make([]byte, 500), make([]byte, 500)}
	if allocs := testing.AllocsPerRun(50, func() {
		_, _ = pAlloc.PaceBurst(bgCtx, small2, zeroSend)
	}); allocs != 0 {
		t.Fatalf("immediate PaceBurst allocated %.1f allocs/op, want 0", allocs)
	}
	small4 := [][]byte{make([]byte, 500), make([]byte, 500), make([]byte, 500), make([]byte, 500)}
	if allocs := testing.AllocsPerRun(10, func() {
		_, _ = pAlloc.PaceBurst(bgCtx, small4, zeroSend)
	}); allocs != 0 {
		t.Fatalf("multi-packet PaceBurst allocated %.1f allocs/op, want 0", allocs)
	}
}

func TestV8Pacer_CongestionBackoffAndPreemption(t *testing.T) {
	p := NewPacketPacer(PacerConfig{
		FPS:               60,
		TargetSpread:      4 * time.Millisecond,
		MaxSpread:         10 * time.Millisecond,
		InitialBitrateBps: 25_000_000,
		MinBitrateBps:     2_000_000,
		MaxBitrateBps:     80_000_000,
	})
	defer p.Close()

	baseSt := p.Stats()
	baseSpread := p.ComputeSpread(15, 15*1140)

	p.OnLossFeedback(0.20, 45.0, 12_000_000)
	lossSt := p.Stats()
	lossSpread := p.ComputeSpread(15, 15*1140)

	if lossSt.TargetBitrateBps >= baseSt.TargetBitrateBps {
		t.Fatalf("expected bitrate backoff on 20%% loss: before=%d after=%d", baseSt.TargetBitrateBps, lossSt.TargetBitrateBps)
	}
	if lossSpread <= baseSpread {
		t.Fatalf("expected pacing spread widening on loss: before=%v after=%v", baseSpread, lossSpread)
	}
	if lossSpread > 7500*time.Microsecond {
		t.Fatalf("backoff spread %v exceeded 60fps frameInterval*0.45 (7.5ms)", lossSpread)
	}

	for range 5 {
		p.OnLossFeedback(0.0, 12.0, 0)
	}
	if recSt := p.Stats(); recSt.TargetBitrateBps <= lossSt.TargetBitrateBps {
		t.Fatalf("expected ProbeBW bitrate recovery on 0%% loss: loss=%d recovered=%d", lossSt.TargetBitrateBps, recSt.TargetBitrateBps)
	}

	pPre := NewPacketPacer(PacerConfig{
		FPS:               10,
		TargetSpread:      40 * time.Millisecond,
		InitialBitrateBps: 2_000_000,
	})
	defer pPre.Close()

	burst := make([][]byte, 20)
	for i := range burst {
		burst[i] = make([]byte, 1140)
	}

	gen := pPre.Generation()
	var sentCount atomic.Int32
	doneCh := make(chan error, 1)
	go func() {
		_, err := pPre.PaceBurstWithGen(context.Background(), gen, burst, func(_ []byte) error {
			if sentCount.Add(1) == 2 {
				go pPre.Preempt()
			}
			return nil
		})
		doneCh <- err
	}()

	select {
	case err := <-doneCh:
		if !errors.Is(err, ErrPacerPreempted) {
			t.Fatalf("expected ErrPacerPreempted, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pacer preemption")
	}

	if got := sentCount.Load(); got >= int32(len(burst)) {
		t.Fatalf("preempted burst should have stopped early, sent %d/%d packets", got, len(burst))
	}
	if st := pPre.Stats(); st.PreemptedBursts == 0 {
		t.Fatalf("expected PreemptedBursts >= 1, got %d", st.PreemptedBursts)
	}
}

func TestV8FEC_CauchyMDSWireFormatAnd20PctLossRecovery(t *testing.T) {
	// 1. GF(2^8) field axioms and disjoint Cauchy row-0 identity.
	for a := 1; a < 256; a++ {
		if gfMul(byte(a), gfInv(byte(a))) != 1 {
			t.Fatalf("gfMul(%d, gfInv(%d)) != 1", a, a)
		}
	}
	for c := byte(0); c < 32; c++ {
		if cauchyStripeCoeff(0, c) != 1 {
			t.Fatalf("row 0 col %d must be 1 (pure XOR fast path)", c)
		}
		for r := byte(1); r < 16; r++ {
			if cauchyStripeCoeff(r, c) == 0 {
				t.Fatalf("Cauchy coeff(%d, %d) must be non-zero", r, c)
			}
		}
	}

	// 2. Multi-block 0x06 H.264 4:4:4 frames with 20% packet loss + unordered delivery.
	rng := rand.New(rand.NewSource(20261226))
	reasm := NewStripeReassembler()
	parityRatio := ParityRatioForChannelLoss(0.20) // 0.25 -> tolerates 20% packet loss on every block

	totalDatagrams := 0
	droppedDatagrams := 0
	recoveredFrames := 0

	for f := uint32(1); f <= 60; f++ {
		var bodyLen int
		switch {
		case f%15 == 1:
			bodyLen = 48_000 // large multi-block High 4:4:4 keyframe
		case f%3 == 0:
			bodyLen = 400 + rng.Intn(700) // tiny delta
		default:
			bodyLen = 3500 + rng.Intn(9500) // medium delta
		}
		isKey := f%15 == 1
		raw := makeRandomV8WireFrame(rng, 1, f, isKey, bodyLen)

		pkts, err := ChunkUDPFECFrame(raw, 1, f, isKey, parityRatio)
		if err != nil {
			t.Fatalf("frame %d ChunkUDPFECFrame failed: %v", f, err)
		}

		// Group packets by block so we drop >= 20% (ceil(n/5), capped at m) inside every block.
		byBlock := make(map[int][][]byte)
		blockM := make(map[int]int)
		for _, pkt := range pkts {
			if len(pkt) > UDPFECMaxPacketBytes {
				t.Fatalf("frame %d datagram %d B exceeds MTU %d B", f, len(pkt), UDPFECMaxPacketBytes)
			}
			hdr, _, err := DecodeStripeHeader(pkt)
			if err != nil {
				t.Fatalf("frame %d DecodeStripeHeader: %v", f, err)
			}
			if (hdr.Flags & StripeFlagUDPFEC) == 0 {
				t.Fatalf("frame %d missing StripeFlagUDPFEC", f)
			}
			byBlock[hdr.BlockIdx()] = append(byBlock[hdr.BlockIdx()], pkt)
			blockM[hdr.BlockIdx()] = int(hdr.M)
		}

		var surviving [][]byte
		for bIdx, bPkts := range byBlock {
			dropCount := min(blockM[bIdx], (len(bPkts)+4)/5) // >= 20% loss per block, within MDS limit m
			for i, pkt := range bPkts {
				totalDatagrams++
				// Rotate drop indices across systematic data shards & parity shards.
				if (i+bIdx+int(f))%len(bPkts) < dropCount {
					droppedDatagrams++
					continue
				}
				surviving = append(surviving, pkt)
			}
		}

		// Shuffle surviving datagrams to simulate out-of-order QUIC datagram arrival.
		rng.Shuffle(len(surviving), func(i, j int) {
			surviving[i], surviving[j] = surviving[j], surviving[i]
		})

		var assembled []byte
		for _, pkt := range surviving {
			out, _, done, err := reasm.Ingest(pkt)
			if err != nil {
				t.Fatalf("frame %d reasm.Ingest failed: %v", f, err)
			}
			if done {
				assembled = out
			}
		}
		if !bytes.Equal(assembled, raw) {
			t.Fatalf("frame %d bit-exact mismatch under 20%% loss (got %d B, want %d B)", f, len(assembled), len(raw))
		}
		hdr, _, err := DecodeV8Header(assembled)
		if err != nil || hdr.FrameID != f || hdr.Magic != WireMagicV8 {
			t.Fatalf("frame %d invalid recovered 0x06 header: hdr=%+v err=%v", f, hdr, err)
		}
		recoveredFrames++
	}

	st := reasm.Stats()
	lossPct := float64(droppedDatagrams) * 100.0 / float64(totalDatagrams)
	if recoveredFrames != 60 || st.FramesCompleted != 60 || st.FECRecoveredFrames == 0 {
		t.Fatalf("unexpected reassembler stats: %+v", st)
	}
	if lossPct < 19.0 {
		t.Fatalf("expected >= 19%% simulated packet loss, got %.2f%% (%d/%d)", lossPct, droppedDatagrams, totalDatagrams)
	}

	// 3. Algebraic stale drop: incomplete older frame 100 is evicted when frame 101 completes.
	f100 := makeRandomV8WireFrame(rng, 2, 100, false, 6000)
	f101 := makeRandomV8WireFrame(rng, 2, 101, false, 6000)
	s100, err := EncodeStripeShards(f100, 2, 100, false, 3, 1, StripeFlagUDPFEC)
	if err != nil {
		t.Fatalf("EncodeStripeShards f100: %v", err)
	}
	s101, err := EncodeStripeShards(f101, 2, 101, false, 3, 1, StripeFlagUDPFEC)
	if err != nil {
		t.Fatalf("EncodeStripeShards f101: %v", err)
	}
	if _, _, done, err := reasm.Ingest(s100[0]); err != nil || done {
		t.Fatalf("partial f100 should not complete")
	}
	for _, idx := range []int{1, 2, 3} {
		out, _, done, err := reasm.Ingest(s101[idx])
		if err != nil {
			t.Fatalf("ingest f101[%d]: %v", idx, err)
		}
		if idx == 3 && (!done || !bytes.Equal(out, f101)) {
			t.Fatalf("f101 failed to complete on 3rd shard")
		}
	}
	for _, idx := range []int{1, 2, 3} {
		if _, _, done, err := reasm.Ingest(s100[idx]); err != nil || done {
			t.Fatalf("late stale shard f100[%d] should be silently dropped", idx)
		}
	}
	stAfter := reasm.Stats()
	if stAfter.StaleDroppedFrames < 1 || stAfter.StaleDroppedShards < 3 {
		t.Fatalf("expected stale drops >= (1 frame, 3 shards), got %+v", stAfter)
	}
}

func TestV8FEC_CrossLanguageByteExactWithPulseFecWasm(t *testing.T) {
	candidates := []string{
		filepath.Join("..", "..", "..", "web", "pulse-fec.wasm"),
		filepath.Join("webui", "pulse-fec.wasm"),
	}
	var wasmPath string
	var info os.FileInfo
	for _, rel := range candidates {
		abs, err := filepath.Abs(rel)
		if err != nil {
			continue
		}
		if st, err := os.Stat(abs); err == nil {
			wasmPath = abs
			info = st
			break
		}
	}
	if wasmPath == "" || info == nil {
		t.Fatalf("pulse-fec.wasm missing in %v", candidates)
	}
	if info.Size() <= 0 || info.Size() >= 60*1024 {
		t.Fatalf("web/pulse-fec.wasm size = %d B, want in (0, 61440)", info.Size())
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary required for cross-language WASM parity verification: %v", err)
	}

	type crossCase struct {
		Name        string
		DataLen     int
		K           int
		M           int
		PresentMask uint32
	}
	cases := []crossCase{
		// Single-erasure XOR fast path + odd non-16-byte shard length.
		{Name: "k2_m1_odd", DataLen: 333, K: 2, M: 1, PresentMask: 0b110},
		// Multi-erasure dropping parity 0 (forces full GF(2^8) Gauss-Jordan).
		{Name: "k8_m4_drop_p0_and_3_data", DataLen: 8903, K: 8, M: 4, PresentMask: 0b1110_1010_1011},
		// Exact 1120-byte SIMD-aligned MTU shards under 20%+ loss.
		{Name: "k16_m5_aligned_1120", DataLen: 16 * 1120, K: 16, M: 5, PresentMask: 0b11111_1010_1111_0110_1101},
		// Max MTU block (k=24, m=6 => 20% loss = 6 dropped data shards recovered by 6 Cauchy parities).
		{Name: "k24_m6_max_20pct", DataLen: 24*1120 - 37, K: 24, M: 6, PresentMask: 0b111111_1110_1101_1011_0111_1101_1110},
		// Small 1-byte edge case.
		{Name: "k1_m2_single_byte", DataLen: 1, K: 1, M: 2, PresentMask: 0b100},
	}

	type jsInputCase struct {
		Name        string `json:"name"`
		DataB64     string `json:"data_b64"`
		GoShardsB64 string `json:"go_shards_b64"`
		K           int    `json:"k"`
		M           int    `json:"m"`
		ShardLen    int    `json:"shard_len"`
		PresentMask uint32 `json:"present_mask"`
	}
	type jsOutputCase struct {
		Name            string `json:"name"`
		WasmParityB64   string `json:"wasm_parity_b64"`
		WasmRecoverB64  string `json:"wasm_recover_b64"`
		EncodeReturnVal int64  `json:"encode_rc"`
		RecoverReturn   int64  `json:"recover_rc"`
	}
	type jsOutput struct {
		Bytes   int            `json:"bytes"`
		Imports []string       `json:"imports"`
		Exports []string       `json:"exports"`
		Results []jsOutputCase `json:"results"`
	}

	rng := rand.New(rand.NewSource(987654321))
	rawDatas := make([][]byte, len(cases))
	goParities := make([][]byte, len(cases))
	shardLens := make([]int, len(cases))
	inCases := make([]jsInputCase, len(cases))

	for i, tc := range cases {
		data := make([]byte, tc.DataLen)
		for j := range data {
			data[j] = byte(rng.Intn(256))
		}
		parity, shardLen, err := CauchyEncodeParity(data, tc.K, tc.M)
		if err != nil {
			t.Fatalf("%s Go CauchyEncodeParity: %v", tc.Name, err)
		}
		shards := make([]byte, (tc.K+tc.M)*shardLen)
		for idx := 0; idx < tc.K+tc.M; idx++ {
			if ((tc.PresentMask >> uint(idx)) & 1) == 0 {
				continue
			}
			if idx < tc.K {
				start := idx * shardLen
				if start < len(data) {
					end := min(start+shardLen, len(data))
					copy(shards[start:start+(end-start)], data[start:end])
				}
			} else {
				pOff := (idx - tc.K) * shardLen
				copy(shards[idx*shardLen:(idx+1)*shardLen], parity[pOff:pOff+shardLen])
			}
		}

		rawDatas[i] = data
		goParities[i] = parity
		shardLens[i] = shardLen
		inCases[i] = jsInputCase{
			Name:        tc.Name,
			DataB64:     base64.StdEncoding.EncodeToString(data),
			GoShardsB64: base64.StdEncoding.EncodeToString(shards),
			K:           tc.K,
			M:           tc.M,
			ShardLen:    shardLen,
			PresentMask: tc.PresentMask,
		}
	}

	reqJSON, err := json.Marshal(map[string]any{
		"wasm_path": wasmPath,
		"cases":     inCases,
	})
	if err != nil {
		t.Fatalf("marshal node request: %v", err)
	}

	nodeScript := `
const fs = require('fs');
(async () => {
  const input = JSON.parse(fs.readFileSync(0, 'utf8'));
  const buf = fs.readFileSync(input.wasm_path);
  const mod = new WebAssembly.Module(buf);
  const imports = WebAssembly.Module.imports(mod).map(i => i.module + '.' + i.name);
  const exportsList = WebAssembly.Module.exports(mod).map(e => e.name);
  const inst = await WebAssembly.instantiate(mod, {});
  const ex = inst.exports;
  if (typeof ex.__wasm_call_ctors === 'function') ex.__wasm_call_ctors();

  const results = [];
  for (const tc of input.cases) {
    const data = Buffer.from(tc.data_b64, 'base64');
    const goShards = Buffer.from(tc.go_shards_b64, 'base64');
    const parityLen = tc.m * tc.shard_len;
    const outDataLen = tc.k * tc.shard_len;

    const dPtr = ex.blood_alloc(Math.max(data.length, 16), 16) >>> 0;
    const pPtr = ex.blood_alloc(Math.max(parityLen, 16), 16) >>> 0;
    new Uint8Array(ex.memory.buffer, dPtr, data.length).set(data);
    const encRc = Number(ex.pulse_cauchy_encode_parity(dPtr, data.length, tc.k >>> 0, tc.m >>> 0, pPtr, parityLen));
    const wasmParity = Buffer.from(new Uint8Array(ex.memory.buffer, pPtr, parityLen));
    ex.blood_free(dPtr, Math.max(data.length, 16));
    ex.blood_free(pPtr, Math.max(parityLen, 16));

    const sPtr = ex.blood_alloc(goShards.length, 16) >>> 0;
    const oPtr = ex.blood_alloc(outDataLen, 16) >>> 0;
    new Uint8Array(ex.memory.buffer, sPtr, goShards.length).set(goShards);
    const recRc = Number(ex.pulse_cauchy_recover(sPtr, goShards.length, tc.present_mask >>> 0, tc.shard_len >>> 0, tc.k >>> 0, tc.m >>> 0, oPtr, outDataLen));
    const wasmRec = Buffer.from(new Uint8Array(ex.memory.buffer, oPtr, outDataLen));
    ex.blood_free(sPtr, goShards.length);
    ex.blood_free(oPtr, outDataLen);

    results.push({
      name: tc.name,
      wasm_parity_b64: wasmParity.toString('base64'),
      wasm_recover_b64: wasmRec.toString('base64'),
      encode_rc: encRc,
      recover_rc: recRc,
    });
  }
  process.stdout.write(JSON.stringify({ bytes: buf.length, imports, exports: exportsList, results }));
})().catch(err => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", nodeScript)
	cmd.Stdin = bytes.NewReader(reqJSON)
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node WASM parity runner failed: %v\noutput: %s", err, string(outBytes))
	}

	var resp jsOutput
	if err := json.Unmarshal(outBytes, &resp); err != nil {
		t.Fatalf("unmarshal node response: %v\nraw: %s", err, string(outBytes))
	}
	if len(resp.Imports) != 0 {
		t.Fatalf("web/pulse-fec.wasm MUST have 0 imports, got %v", resp.Imports)
	}
	expSet := make(map[string]bool, len(resp.Exports))
	for _, name := range resp.Exports {
		expSet[name] = true
	}
	for _, reqExp := range []string{"memory", "blood_alloc", "blood_free", "pulse_cauchy_encode_parity", "pulse_cauchy_recover"} {
		if !expSet[reqExp] {
			t.Fatalf("web/pulse-fec.wasm missing required export %q (got %v)", reqExp, resp.Exports)
		}
	}

	for i, tc := range cases {
		res := resp.Results[i]
		wantParityLen := int64(tc.M * shardLens[i])
		wantOutLen := int64(tc.K * shardLens[i])
		if res.EncodeReturnVal != wantParityLen {
			t.Fatalf("%s WASM encode_rc = %d, want %d", tc.Name, res.EncodeReturnVal, wantParityLen)
		}
		if res.RecoverReturn != wantOutLen {
			t.Fatalf("%s WASM recover_rc = %d, want %d", tc.Name, res.RecoverReturn, wantOutLen)
		}

		wasmParity, err := base64.StdEncoding.DecodeString(res.WasmParityB64)
		if err != nil {
			t.Fatalf("%s decode wasm parity: %v", tc.Name, err)
		}
		if !bytes.Equal(wasmParity, goParities[i]) {
			t.Fatalf("%s BYTE MISMATCH between Go CauchyEncodeParity and web/pulse-fec.wasm!", tc.Name)
		}

		wasmRecovered, err := base64.StdEncoding.DecodeString(res.WasmRecoverB64)
		if err != nil {
			t.Fatalf("%s decode wasm recovered: %v", tc.Name, err)
		}
		if !bytes.Equal(wasmRecovered[:len(rawDatas[i])], rawDatas[i]) {
			t.Fatalf("%s web/pulse-fec.wasm failed to recover Go-encoded shards bit-exactly!", tc.Name)
		}

		// Reverse direction: feed WASM-produced parity shards into Go CauchyRecover!
		wasmShards := make([]byte, (tc.K+tc.M)*shardLens[i])
		for idx := 0; idx < tc.K+tc.M; idx++ {
			if ((tc.PresentMask >> uint(idx)) & 1) == 0 {
				continue
			}
			if idx < tc.K {
				start := idx * shardLens[i]
				if start < len(rawDatas[i]) {
					end := min(start+shardLens[i], len(rawDatas[i]))
					copy(wasmShards[start:start+(end-start)], rawDatas[i][start:end])
				}
			} else {
				pOff := (idx - tc.K) * shardLens[i]
				copy(wasmShards[idx*shardLens[i]:(idx+1)*shardLens[i]], wasmParity[pOff:pOff+shardLens[i]])
			}
		}
		goRecovered, err := CauchyRecover(wasmShards, tc.PresentMask, shardLens[i], tc.K, tc.M)
		if err != nil {
			t.Fatalf("%s Go CauchyRecover on WASM parity failed: %v", tc.Name, err)
		}
		if !bytes.Equal(goRecovered[:len(rawDatas[i])], rawDatas[i]) {
			t.Fatalf("%s Go CauchyRecover mismatch on WASM-encoded parity shards!", tc.Name)
		}
	}
}

type mockAudioSink struct {
	mu      sync.Mutex
	packets [][]byte
}

func (m *mockAudioSink) SendAudioFrame(pkt []byte) {
	cp := make([]byte, len(pkt))
	copy(cp, pkt)
	m.mu.Lock()
	m.packets = append(m.packets, cp)
	m.mu.Unlock()
}

func (m *mockAudioSink) Snapshot() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]byte, len(m.packets))
	copy(out, m.packets)
	return out
}

func TestV8Audio_HeaderCodecVADSilenceSuppressionAndSyncPTS(t *testing.T) {
	wantHdr := AudioFrameHeader{
		Magic:       AudioWireMagic,
		Codec:       AudioCodecOpus,
		Channels:    2,
		FrameMs:     20,
		SampleRate:  48000,
		Seq:         0x11223344,
		ServerPtsUs: 0x0102030405060708,
	}
	payload := []byte{0xaa, 0xbb, 0xcc, 0xdd}
	pkt, err := EncodeAudioFrame(wantHdr, payload)
	if err != nil {
		t.Fatalf("EncodeAudioFrame failed: %v", err)
	}
	if len(pkt) != AudioWireHeaderLen+len(payload) {
		t.Fatalf("packet len = %d, want %d", len(pkt), AudioWireHeaderLen+len(payload))
	}
	if pkt[0] != 0x04 || pkt[1] != 2 || pkt[2] != 2 || pkt[3] != 20 {
		t.Fatalf("header prefix bytes = %x, want 04 02 02 14", pkt[:4])
	}
	if got := binary.LittleEndian.Uint32(pkt[4:8]); got != 48000 {
		t.Fatalf("offset 4..8 sample_rate = %d, want 48000", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[8:12]); got != 0x11223344 {
		t.Fatalf("offset 8..12 seq = 0x%x, want 0x11223344", got)
	}
	if got := binary.LittleEndian.Uint64(pkt[12:20]); got != 0x0102030405060708 {
		t.Fatalf("offset 12..20 server_pts_us = 0x%x, want 0x0102030405060708", got)
	}

	gotHdr, gotPayload, err := DecodeAudioHeader(pkt)
	if err != nil || gotHdr != wantHdr || !bytes.Equal(gotPayload, payload) {
		t.Fatalf("round-trip mismatch: hdr=%+v payload=%x err=%v", gotHdr, gotPayload, err)
	}
	if _, _, err := DecodeAudioHeader(pkt[:19]); err == nil {
		t.Fatal("expected error on truncated 19-byte audio header")
	}

	silence := GeneratePCM16SilenceFrame(48000, 2, 20)
	if len(silence) != 3840 {
		t.Fatalf("20ms 48kHz stereo PCM16 size = %d, want 3840", len(silence))
	}
	var frames [][]byte
	for range 5 {
		frames = append(frames, silence)
	}
	for i := range 4 {
		frames = append(frames, GeneratePCM16SineFrame(440, 10000, 48000, 2, 20, i))
	}
	for range 8 {
		frames = append(frames, silence)
	}

	var fakePts atomic.Uint64
	fakePts.Store(1_000_000)
	ab := NewDesktopAudioBroadcaster(AudioConfig{
		SampleRate:            48000,
		Channels:              2,
		FrameMs:               20,
		Source:                NewPatternAudioSource(frames, 20, false),
		SilenceHangoverFrames: 2,
		PTSFunc:               func() uint64 { return fakePts.Add(20_000) },
	})
	sink := &mockAudioSink{}
	ab.Subscribe(1, sink)

	if !ab.Start() {
		t.Fatal("expected Start() to succeed with PatternAudioSource")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ab.Stats().FramesCaptured == uint64(len(frames)) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	ab.Close()

	st := ab.Stats()
	if st.FramesCaptured != 17 || st.FramesSent != 6 || st.FramesSuppressed != 11 {
		t.Fatalf("unexpected VAD stats: %+v", st)
	}
	if st.BytesSent != 6*(AudioWireHeaderLen+3840) {
		t.Fatalf("BytesSent = %d, want %d", st.BytesSent, 6*(AudioWireHeaderLen+3840))
	}

	received := sink.Snapshot()
	var prevPts uint64
	for i, rp := range received {
		hdr, pay, err := DecodeAudioHeader(rp)
		if err != nil || hdr.Codec != AudioCodecPCM16 || hdr.Seq != uint32(i+1) || len(pay) != 3840 {
			t.Fatalf("packet %d unexpected hdr=%+v len=%d err=%v", i, hdr, len(pay), err)
		}
		if hdr.ServerPtsUs <= prevPts {
			t.Fatalf("packet %d non-monotonic PTS: %d <= %d", i, hdr.ServerPtsUs, prevPts)
		}
		prevPts = hdr.ServerPtsUs
	}

	abSil := NewDesktopAudioBroadcaster(AudioConfig{
		Source: NewSilenceAudioSource(48000, 2, 20, 10, false),
	})
	if !abSil.Start() {
		t.Fatal("expected silent source to start")
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if abSil.Stats().FramesCaptured == 10 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	abSil.Close()
	if silSt := abSil.Stats(); silSt.FramesSent != 0 || silSt.BytesSent != 0 || silSt.FramesSuppressed != 10 {
		t.Fatalf("pure silence must emit 0 B/s: %+v", silSt)
	}

	abOpus := NewDesktopAudioBroadcaster(AudioConfig{
		ParecPath:             "none",
		SilenceHangoverFrames: -1,
		Encoder: func(pcm []byte) (byte, []byte, error) {
			return AudioCodecOpus, []byte{0xf8, byte(len(pcm) >> 8), byte(len(pcm))}, nil
		},
	})
	defer abOpus.Close()
	opusPkt, ok := abOpus.IngestPCM16Frame(GeneratePCM16SineFrame(880, 16000, 48000, 2, 20, 0), 555000)
	if !ok {
		t.Fatal("expected voiced frame to encode with Opus hook")
	}
	oHdr, oPay, err := DecodeAudioHeader(opusPkt)
	if err != nil || oHdr.Codec != AudioCodecOpus || oHdr.ServerPtsUs != 555000 || len(oPay) != 3 {
		t.Fatalf("unexpected Opus frame: hdr=%+v payload=%x err=%v", oHdr, oPay, err)
	}

	abNone := NewDesktopAudioBroadcaster(AudioConfig{ParecPath: "none"})
	if abNone.Start() {
		t.Fatal("expected Start() == false when parec is unavailable")
	}
	if noneSt := abNone.Stats(); noneSt.Available || noneSt.Running || noneSt.Source != "none" {
		t.Fatalf("expected graceful unavailable no-op stats, got %+v", noneSt)
	}
	abNone.Close()
}

func TestV8WebTransport_CertHashEndpointAndW3CConstraints(t *testing.T) {
	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:   "127.0.0.1:0",
		CertValidity: 30 * 24 * time.Hour, // intentionally exceed 14d -> must clamp <= 14d
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server failed: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = srv.Close() }()

	leaf := srv.CertLeaf()
	if leaf == nil {
		t.Fatal("CertLeaf is nil")
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		t.Fatalf("expected ECDSA P-256 cert, got %T", leaf.PublicKey)
	}
	if leaf.IsCA {
		t.Fatal("W3C serverCertificateHashes leaf cert must not be a CA")
	}
	validity := leaf.NotAfter.Sub(leaf.NotBefore)
	if validity <= 0 || validity > 14*24*time.Hour {
		t.Fatalf("cert validity = %v, MUST be in (0, 14d] for W3C WebTransport", validity)
	}

	wantHash := sha256.Sum256(leaf.Raw)
	if srv.CertHashSHA256() != wantHash {
		t.Fatal("CertHashSHA256 mismatch")
	}
	wantB64 := base64.StdEncoding.EncodeToString(wantHash[:])
	if srv.CertHashSHA256Base64() != wantB64 {
		t.Fatalf("CertHashSHA256Base64 = %q, want %q", srv.CertHashSHA256Base64(), wantB64)
	}

	preRec := httptest.NewRecorder()
	preReq := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:18774/wt-cert-hash", nil)
	srv.HandleCertHash(preRec, preReq)
	if preRec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS /wt-cert-hash status = %d, want 204", preRec.Code)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18774/wt-cert-hash", nil)
	req.Host = "127.0.0.1:18774"
	srv.HandleCertHash(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /wt-cert-hash status = %d, want 200", rec.Code)
	}

	var payload WebTransportCertHashResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal /wt-cert-hash failed: %v", err)
	}
	if payload.Hash != wantB64 || payload.Port != srv.Port() || payload.Port <= 0 || payload.URL != srv.URL("127.0.0.1") {
		t.Fatalf("unexpected /wt-cert-hash response: %+v", payload)
	}
}

func dialV8WebTransportWithPinnedHash(
	t *testing.T,
	wtURL string,
	expectedHashB64 string,
) (*webtransport.Dialer, *webtransport.Session) {
	t.Helper()
	expectedHash, err := base64.StdEncoding.DecodeString(expectedHashB64)
	if err != nil || len(expectedHash) != 32 {
		t.Fatalf("invalid expectedHashB64: %v", err)
	}

	d := &webtransport.Dialer{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // Pin leaf certificate SHA-256 directly, matching W3C serverCertificateHashes.
			NextProtos:         []string{http3.NextProtoH3},
			MinVersion:         tls.VersionTLS13,
			VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				if len(rawCerts) == 0 {
					return errors.New("no peer certificate")
				}
				sum := sha256.Sum256(rawCerts[0])
				if !bytes.Equal(sum[:], expectedHash) {
					return errors.New("serverCertificateHashes SHA-256 mismatch")
				}
				return nil
			},
		},
		QUICConfig: &quic.Config{
			EnableDatagrams:                  true,
			EnableStreamResetPartialDelivery: true,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rsp, sess, err := d.Dial(ctx, wtURL, nil)
	if err != nil {
		t.Fatalf("WebTransport Dial(%s) failed: %v", wtURL, err)
	}
	if rsp.StatusCode != http.StatusOK {
		t.Fatalf("WebTransport HTTP status = %d, want 200", rsp.StatusCode)
	}
	return d, sess
}

type mockV8Host struct {
	mu           sync.Mutex
	nextID       atomic.Uint64
	clients      map[uint64]V8FrameSink
	acks         []struct{ cid uint64; ep, fid uint32 }
	keyframeReqs atomic.Int32
	activityCnt  atomic.Int32
}

func newMockV8Host() *mockV8Host {
	return &mockV8Host{clients: make(map[uint64]V8FrameSink)}
}

func (m *mockV8Host) NextClientID() uint64 { return m.nextID.Add(1) }
func (m *mockV8Host) BuildHello() HelloMessage {
	return HelloMessage{Type: "hello", Codec: CodecHigh444, Profile: ProfileHigh444, W: 1920, H: 1080, FPS: 60}
}
func (m *mockV8Host) AddClient(s V8FrameSink) {
	m.mu.Lock()
	m.clients[s.ClientID()] = s
	m.mu.Unlock()
}
func (m *mockV8Host) RemoveClient(s V8FrameSink) {
	m.mu.Lock()
	delete(m.clients, s.ClientID())
	m.mu.Unlock()
}
func (m *mockV8Host) OnClientFrameAck(clientID uint64, epoch, fid uint32) {
	m.mu.Lock()
	m.acks = append(m.acks, struct{ cid uint64; ep, fid uint32 }{clientID, epoch, fid})
	m.mu.Unlock()
}
func (m *mockV8Host) RequestKeyframe() { m.keyframeReqs.Add(1) }
func (m *mockV8Host) NotifyActivity()  { m.activityCnt.Add(1) }

type mockTextSource struct {
	mu   sync.Mutex
	subs map[TextSender]struct{}
	init string
}

func (m *mockTextSource) SubscribeText(s TextSender) {
	m.mu.Lock()
	if m.subs == nil {
		m.subs = make(map[TextSender]struct{})
	}
	m.subs[s] = struct{}{}
	initMsg := m.init
	m.mu.Unlock()
	if initMsg != "" {
		s.SendText(initMsg)
	}
}
func (m *mockTextSource) UnsubscribeText(s TextSender) {
	m.mu.Lock()
	delete(m.subs, s)
	m.mu.Unlock()
}

func TestV8WebTransport_LiveQUIC0x06Frames20PctLossControlAndAudio(t *testing.T) {
	host := newMockV8Host()
	textSrc := &mockTextSource{init: `{"t":"cur","w":16,"h":16,"hx":1,"hy":1,"png":"AA=="}`}

	audioBroadcaster := NewDesktopAudioBroadcaster(AudioConfig{
		ParecPath:             "none",
		SilenceHangoverFrames: -1,
		PTSFunc:               func() uint64 { return 424242 },
	})
	defer audioBroadcaster.Close()

	var (
		mu          sync.Mutex
		gotInputs   []string
		gotCursors  int
		gotClipText string
		gotResizeW  int
		gotResizeH  int
		gotResizeDP float64
		gotCtrl     = make(map[string]int)
	)

	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:      "127.0.0.1:0",
		Host:            host,
		Watcher:         textSrc,
		Audio:           audioBroadcaster,
		InitialLossRate: 0.20, // protect against 20% packet loss from frame 1
		PacerConfig: PacerConfig{
			FPS:          60,
			TargetSpread: 3500 * time.Microsecond,
		},
		OnInput: func(_ uint64, ev InputEvent) {
			mu.Lock()
			gotInputs = append(gotInputs, ev.Type)
			mu.Unlock()
		},
		OnCursor: func(_ uint64, _ []byte) {
			mu.Lock()
			gotCursors++
			mu.Unlock()
		},
		OnClipboard: func(_ uint64, text string, _ []byte) {
			mu.Lock()
			gotClipText = text
			mu.Unlock()
		},
		OnResize: func(_ uint64, w, h int, dpr float64) {
			mu.Lock()
			gotResizeW, gotResizeH, gotResizeDP = w, h, dpr
			mu.Unlock()
		},
		OnControlEvent: func(_ uint64, raw []byte) {
			var p wtTypeProbe
			if json.Unmarshal(raw, &p) == nil {
				mu.Lock()
				gotCtrl[p.Type]++
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server failed: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = srv.Close() }()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18774/wt-cert-hash", nil)
	req.Host = "127.0.0.1:18774"
	srv.HandleCertHash(rec, req)
	var certResp WebTransportCertHashResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &certResp); err != nil {
		t.Fatalf("parse /wt-cert-hash: %v", err)
	}

	dialer, clientSess := dialV8WebTransportWithPinnedHash(t, certResp.URL, certResp.Hash)
	defer dialer.Close()

	// 1. Accept dedicated server-opened bidi control stream: receive hello + initial cursor (`cur`).
	ctrlCtx, ctrlCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctrlCancel()
	ctrlStream, err := clientSess.AcceptStream(ctrlCtx)
	if err != nil {
		_ = clientSess.CloseWithError(0, "accept failed")
		t.Fatalf("AcceptStream(control) failed: %v", err)
	}
	defer func() {
		_ = ctrlStream.Close()
		_ = clientSess.CloseWithError(0, "test done")
		deadline := time.Now().Add(2 * time.Second)
		for srv.SessionCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}()
	ctrlReader := bufio.NewReader(ctrlStream)
	helloLine, err := ctrlReader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read hello failed: %v", err)
	}
	var hello WebTransportV8HelloMessage
	if err := json.Unmarshal(bytes.TrimSpace(helloLine), &hello); err != nil {
		t.Fatalf("unmarshal hello: %v (%q)", err, string(helloLine))
	}
	if hello.Type != "hello" || hello.Codec != CodecHigh444 || hello.Profile != ProfileHigh444 || hello.Transport != "webtransport-h3-quic" {
		t.Fatalf("unexpected v8 hello: %+v", hello)
	}

	curLine, err := ctrlReader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read initial cursor failed: %v", err)
	}
	if !bytes.Contains(curLine, []byte(`"t":"cur"`)) {
		t.Fatalf("expected initial cursor line, got %q", string(curLine))
	}

	// Server -> client clipboard push over bidi control stream.
	srv.BroadcastClipboard("hello-from-v8-host")
	clipLine, err := ctrlReader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read server clip failed: %v", err)
	}
	var clipMsg WebTransportClipboardMessage
	if err := json.Unmarshal(bytes.TrimSpace(clipLine), &clipMsg); err != nil || clipMsg.Type != "clip" || clipMsg.Text != "hello-from-v8-host" {
		t.Fatalf("unexpected server clip message: %q err=%v", string(clipLine), err)
	}

	// 2. Live 0x06 H.264 4:4:4 frames over 0x53 Cauchy-FEC QUIC datagrams with simulated 20% packet loss!
	rng := rand.New(rand.NewSource(20261226))
	keyRaw := makeRandomV8WireFrame(rng, 1, 1, true, 34_000)   // multi-block High 4:4:4 keyframe
	delta1Raw := makeRandomV8WireFrame(rng, 1, 2, false, 12_000)
	delta2Raw := makeRandomV8WireFrame(rng, 1, 3, false, 420)

	srv.BroadcastFrame(keyRaw, 1, true)
	srv.BroadcastFrame(delta1Raw, 1, false)
	srv.BroadcastFrame(delta2Raw, 1, false)

	reasm := NewStripeReassembler()
	recvCtx, recvCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer recvCancel()

	gotFrames := make(map[uint32][]byte)
	blockSeen := make(map[uint64]int)
	totalDgrams := 0
	droppedDgrams := 0

	for len(gotFrames) < 3 {
		dgram, err := clientSess.ReceiveDatagram(recvCtx)
		if err != nil {
			t.Fatalf("ReceiveDatagram failed (got %d/3 frames): %v", len(gotFrames), err)
		}
		if len(dgram) > UDPFECMaxPacketBytes {
			t.Fatalf("QUIC datagram len=%d exceeds MTU cap %d", len(dgram), UDPFECMaxPacketBytes)
		}
		hdr, _, err := DecodeStripeHeader(dgram)
		if err != nil {
			t.Fatalf("DecodeStripeHeader failed: %v", err)
		}
		if (hdr.Flags & StripeFlagUDPFEC) == 0 {
			t.Fatalf("QUIC datagram missing StripeFlagUDPFEC")
		}
		totalDgrams++

		// Simulate deterministic 20% packet loss (drop 1 of every 5 shards per frame/block,
		// ensuring at least 1 shard dropped on small blocks too while staying within m).
		bKey := (uint64(hdr.FrameID) << 8) | uint64(hdr.BlockIdx())
		seqInBlock := blockSeen[bKey]
		blockSeen[bKey] = seqInBlock + 1
		if seqInBlock%5 == 0 {
			droppedDgrams++
			continue
		}

		out, outHdr, done, err := reasm.Ingest(dgram)
		if err != nil {
			t.Fatalf("reasm.Ingest failed: %v", err)
		}
		if done {
			gotFrames[outHdr.FrameID] = out
		}
	}

	dropPct := float64(droppedDgrams) * 100.0 / float64(totalDgrams)
	if dropPct < 19.0 {
		t.Fatalf("expected >= 19%% simulated QUIC datagram loss, got %.2f%% (%d/%d)", dropPct, droppedDgrams, totalDgrams)
	}
	if !bytes.Equal(gotFrames[1], keyRaw) {
		t.Fatalf("keyframe 0x06 bit-exact mismatch under 20%% loss")
	}
	if !bytes.Equal(gotFrames[2], delta1Raw) {
		t.Fatalf("delta1 0x06 bit-exact mismatch under 20%% loss")
	}
	if !bytes.Equal(gotFrames[3], delta2Raw) {
		t.Fatalf("delta2 0x06 bit-exact mismatch under 20%% loss")
	}
	if decKey, _, err := DecodeV8Header(gotFrames[1]); err != nil || decKey.FrameID != 1 || (decKey.Flags&FlagV8IsKey) == 0 || (decKey.Flags&FlagV8Is444) == 0 {
		t.Fatalf("recovered keyframe 0x06 header invalid: %+v err=%v", decKey, err)
	}
	if reasm.Stats().FECRecoveredFrames < 3 {
		t.Fatalf("expected all 3 frames recovered via Cauchy FEC, got %+v", reasm.Stats())
	}

	// 3. Exercise full bidi NDJSON control stream: ack, kf, input (m/b/k/w/wp/paste/release/input), cur, clip, resize, fec_feedback!
	controlMsgs := []string{
		`{"t":"ack","ep":1,"fid":3}`,
		`{"t":"kf"}`,
		`{"t":"m","x":0.5,"y":0.5}`,
		`{"t":"b","b":1,"d":true,"x":0.5,"y":0.5}`,
		`{"t":"cur","op":"sync"}`,
		`{"t":"clip","text":"copied-from-browser"}`,
		`{"t":"resize","w":2560,"h":1440,"dpr":2}`,
		`{"t":"fec_feedback","loss_rate":0.22,"rtt_ms":42.0,"recv_bps":10000000}`,
	}
	for _, msg := range controlMsgs {
		if _, err := ctrlStream.Write([]byte(msg + "\n")); err != nil {
			t.Fatalf("write control msg %s failed: %v", msg, err)
		}
	}

	// Also verify client-initiated bidi stream + unreliable JSON control datagram both work.
	clientBidi, err := clientSess.OpenStreamSync(ctrlCtx)
	if err != nil {
		t.Fatalf("client OpenStreamSync failed: %v", err)
	}
	if _, err := clientBidi.Write([]byte(`{"t":"k","ks":65,"d":true}` + "\n")); err != nil {
		t.Fatalf("write on client bidi stream failed: %v", err)
	}
	_ = clientBidi.Close()
	if err := clientSess.SendDatagram([]byte(`{"t":"m","x":0.6,"y":0.4}`)); err != nil {
		t.Fatalf("SendDatagram control input failed: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ready := gotCtrl["ack"] >= 1 &&
			gotCtrl["kf"] >= 1 &&
			gotCtrl["m"] >= 2 &&
			gotCtrl["b"] >= 1 &&
			gotCtrl["k"] >= 1 &&
			gotCtrl["cur"] >= 1 &&
			gotCtrl["clip"] >= 1 &&
			gotCtrl["resize"] >= 1 &&
			gotCtrl["fec_feedback"] >= 1
		mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	if gotCtrl["ack"] < 1 || gotCtrl["kf"] < 1 || gotCtrl["m"] < 2 || gotCtrl["b"] < 1 || gotCtrl["k"] < 1 {
		t.Fatalf("missing control events: %+v", gotCtrl)
	}
	if gotCursors < 1 || gotClipText != "copied-from-browser" || gotResizeW != 2560 || gotResizeH != 1440 || gotResizeDP != 2 {
		t.Fatalf("control dispatch mismatch: cursors=%d clip=%q resize=%dx%d@%.1f", gotCursors, gotClipText, gotResizeW, gotResizeH, gotResizeDP)
	}
	if len(gotInputs) < 4 {
		t.Fatalf("expected >= 4 input callbacks, got %v", gotInputs)
	}
	mu.Unlock()

	host.mu.Lock()
	if len(host.acks) < 1 || host.acks[0].ep != 1 || host.acks[0].fid != 3 {
		t.Fatalf("host did not receive ack(1,3): %+v", host.acks)
	}
	host.mu.Unlock()
	if host.keyframeReqs.Load() < 1 || host.activityCnt.Load() < 3 {
		t.Fatalf("host kf=%d activity=%d", host.keyframeReqs.Load(), host.activityCnt.Load())
	}

	sess, ok := srv.Session(hello.ClientID)
	if !ok {
		t.Fatalf("active session %d missing", hello.ClientID)
	}
	if sess.LossRate() < 0.21 || sess.Pacer().Stats().TargetBitrateBps >= PacerDefaultInitialBitrateBps {
		t.Fatalf("fec_feedback did not update loss/pacer: loss=%.2f bitrate=%d", sess.LossRate(), sess.Pacer().Stats().TargetBitrateBps)
	}

	// 4. Live 0x04 audio over WebTransport:
	//    (a) Full 20 ms 48 kHz stereo PCM16 (3860 B) over 0-HoL unidirectional QUIC stream.
	tonePCM := GeneratePCM16SineFrame(440, 12000, 48000, 2, 20, 0)
	sentPkt, ok := audioBroadcaster.IngestPCM16Frame(tonePCM, 998877)
	if !ok || len(sentPkt) != AudioWireHeaderLen+AudioDefaultPCM16FrameBytes {
		t.Fatalf("IngestPCM16Frame failed: ok=%v len=%d", ok, len(sentPkt))
	}
	uniCtx, uniCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer uniCancel()
	uniStr, err := clientSess.AcceptUniStream(uniCtx)
	if err != nil {
		t.Fatalf("AcceptUniStream(PCM16 audio) failed: %v", err)
	}
	gotAudioRaw, err := io.ReadAll(uniStr)
	if err != nil {
		t.Fatalf("ReadAll(PCM16 audio) failed: %v", err)
	}
	audioHdr, audioPayload, err := DecodeAudioHeader(gotAudioRaw)
	if err != nil || audioHdr.Codec != AudioCodecPCM16 || audioHdr.ServerPtsUs != 998877 || !bytes.Equal(audioPayload, tonePCM) {
		t.Fatalf("PCM16 audio mismatch: hdr=%+v len=%d err=%v", audioHdr, len(audioPayload), err)
	}

	//    (b) Compact Opus-sized 0x04 packet (<= 1150 B) over live QUIC datagram.
	opusPayload := []byte{0xfc, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}
	opusPkt, err := EncodeAudioFrame(AudioFrameHeader{
		Codec:       AudioCodecOpus,
		Channels:    2,
		FrameMs:     20,
		SampleRate:  48000,
		Seq:         2,
		ServerPtsUs: 1018877,
	}, opusPayload)
	if err != nil {
		t.Fatalf("EncodeAudioFrame(Opus): %v", err)
	}
	sess.SendAudioFrame(opusPkt)

	dgramAudioCtx, dgramAudioCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer dgramAudioCancel()
	var gotOpusDgram []byte
	for {
		dgram, err := clientSess.ReceiveDatagram(dgramAudioCtx)
		if err != nil {
			t.Fatalf("ReceiveDatagram(Opus audio) failed: %v", err)
		}
		if len(dgram) > 0 && dgram[0] == StripeMagic {
			continue
		}
		gotOpusDgram = dgram
		break
	}
	opusHdr, gotOpusPayload, err := DecodeAudioHeader(gotOpusDgram)
	if err != nil || opusHdr.Codec != AudioCodecOpus || opusHdr.ServerPtsUs != 1018877 || !bytes.Equal(gotOpusPayload, opusPayload) {
		t.Fatalf("Opus datagram mismatch: hdr=%+v payload=%x err=%v", opusHdr, gotOpusPayload, err)
	}
}

func TestV8WebTransport_MultiClientConcurrentAndBroadcasterWiring(t *testing.T) {
	broadcaster := NewV8Broadcaster(":999", DefaultPreset, 1920, 1080, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer broadcaster.Close()
	// Also confirm typed-nil Watcher / Injector / SemanticBridge never panic!
	var nilWatcher *XWatcher
	var nilInjector *XInputInjector
	var nilSemantic *SemanticBridge

	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:     "127.0.0.1:0",
		Host:           broadcaster,
		Watcher:        nilWatcher,
		Injector:       nilInjector,
		SemanticBridge: nilSemantic,
		PacerConfig: PacerConfig{
			FPS:          60,
			TargetSpread: 3 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server failed: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = srv.Close() }()

	url := srv.URL("127.0.0.1")
	hash := srv.CertHashSHA256Base64()

	d1, s1 := dialV8WebTransportWithPinnedHash(t, url, hash)
	defer d1.Close()
	d2, s2 := dialV8WebTransportWithPinnedHash(t, url, hash)
	defer d2.Close()

	var ctrl1, ctrl2 *webtransport.Stream
	defer func() {
		if ctrl1 != nil {
			_ = ctrl1.Close()
		}
		if ctrl2 != nil {
			_ = ctrl2.Close()
		}
		_ = s1.CloseWithError(0, "done")
		_ = s2.CloseWithError(0, "done")
		deadline := time.Now().Add(2 * time.Second)
		for srv.SessionCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}()

	readHello := func(s *webtransport.Session) *webtransport.Stream {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		str, err := s.AcceptStream(ctx)
		if err != nil {
			t.Fatalf("AcceptStream hello failed: %v", err)
		}
		line, err := bufio.NewReader(str).ReadBytes('\n')
		if err != nil {
			t.Fatalf("read hello failed: %v", err)
		}
		var h WebTransportV8HelloMessage
		if err := json.Unmarshal(bytes.TrimSpace(line), &h); err != nil || h.Type != "hello" || h.W != 1920 || h.H != 1080 || h.Codec != CodecHigh444 {
			t.Fatalf("unexpected broadcaster hello: %q err=%v", string(line), err)
		}
		return str
	}

	ctrl1 = readHello(s1)
	ctrl2 = readHello(s2)

	if st := broadcaster.Stats(); st.WSViewers != 2 {
		t.Fatalf("broadcaster viewers = %d, want 2", st.WSViewers)
	}

	_ = ctrl1.Close()
	ctrl1 = nil
	_ = s1.CloseWithError(0, "client1 leave")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if srv.SessionCount() == 1 && broadcaster.Stats().WSViewers == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if srv.SessionCount() != 1 || broadcaster.Stats().WSViewers != 1 {
		t.Fatalf("after client 1 disconnect: sessions=%d viewers=%d, want 1/1", srv.SessionCount(), broadcaster.Stats().WSViewers)
	}

	// Client 2 still receives a full 32 KB multi-block 0x06 keyframe bit-exactly over live QUIC datagrams!
	rng := rand.New(rand.NewSource(4242))
	bigKey := makeRandomV8WireFrame(rng, 2, 10, true, 32_000)
	srv.BroadcastFrame(bigKey, 2, true)

	reasm := NewStripeReassembler()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		dgram, err := s2.ReceiveDatagram(ctx)
		if err != nil {
			t.Fatalf("client 2 ReceiveDatagram failed: %v", err)
		}
		if len(dgram) > UDPFECMaxPacketBytes {
			t.Fatalf("datagram len %d exceeds MTU cap %d", len(dgram), UDPFECMaxPacketBytes)
		}
		out, _, done, err := reasm.Ingest(dgram)
		if err != nil {
			t.Fatalf("client 2 reasm.Ingest failed: %v", err)
		}
		if done {
			if !bytes.Equal(out, bigKey) {
				t.Fatalf("client 2 multi-block keyframe mismatch: got %d B, want %d B", len(out), len(bigKey))
			}
			break
		}
	}
}
