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
	"encoding/json"
	"errors"
	"math/rand"
	"net/http"
	"net/http/httptest"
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

func makeRandomGPUWireFrame(rng *rand.Rand, epoch, fid uint32, isKey bool, bodyLen int) []byte {
	flags := FlagV8Is444
	if isKey {
		flags |= FlagV8IsKey
	}
	body := make([]byte, bodyLen)
	if bodyLen >= 6 {
		body[0], body[1], body[2], body[3] = 0x00, 0x00, 0x00, 0x01
		if isKey {
			body[4] = 0x26 // HEVC IDR_W_RADL NAL header
		} else {
			body[4] = 0x02 // HEVC TRAIL_R NAL header
		}
		body[5] = 0x01
		for i := 6; i < bodyLen; i++ {
			body[i] = byte(rng.Intn(256))
		}
	}
	hdr := V8FrameHeader{
		Magic:       WireMagicV8,
		Flags:       flags,
		Width:       3024,
		Height:      1964,
		Epoch:       epoch,
		FrameID:     fid,
		ServerPtsUs: uint64(fid) * 16667,
		GrabConvUs:  420,
		EncUs:       1650,
		CRFQ4:       EncodeCRFQ4(18.0),
	}
	return EncodeV8Frame(hdr, body)
}

type mockWTTransportHost struct {
	mu           sync.Mutex
	nextID       atomic.Uint64
	clients      map[uint64]V8FrameSink
	acks         []struct{ cid uint64; ep, fid uint32 }
	keyframeReqs atomic.Int32
	activityCnt  atomic.Int32
}

func newMockWTTransportHost() *mockWTTransportHost {
	return &mockWTTransportHost{clients: make(map[uint64]V8FrameSink)}
}

func (m *mockWTTransportHost) NextClientID() uint64 { return m.nextID.Add(1) }
func (m *mockWTTransportHost) BuildHello() HelloMessage {
	codec, prof := CodecInfoForStream(CodecTypeHEVC, Chroma444, 3024, 1964, 60)
	return HelloMessage{
		Type:    "hello",
		Codec:   codec,
		Profile: prof,
		Chroma:  string(Chroma444),
		W:       3024,
		H:       1964,
		FPS:     60,
	}
}
func (m *mockWTTransportHost) AddClient(s V8FrameSink) {
	m.mu.Lock()
	m.clients[s.ClientID()] = s
	m.mu.Unlock()
}
func (m *mockWTTransportHost) RemoveClient(s V8FrameSink) {
	m.mu.Lock()
	delete(m.clients, s.ClientID())
	m.mu.Unlock()
}
func (m *mockWTTransportHost) OnClientFrameAck(clientID uint64, epoch, fid uint32) {
	m.mu.Lock()
	m.acks = append(m.acks, struct{ cid uint64; ep, fid uint32 }{clientID, epoch, fid})
	m.mu.Unlock()
}
func (m *mockWTTransportHost) RequestKeyframe() { m.keyframeReqs.Add(1) }
func (m *mockWTTransportHost) NotifyActivity()  { m.activityCnt.Add(1) }

func dialGPUWebTransport(
	t *testing.T,
	wtURL string,
	expectedHashB64 string,
	headers http.Header,
) (*webtransport.Dialer, *http.Response, *webtransport.Session, error) {
	t.Helper()
	expectedHash, err := base64.StdEncoding.DecodeString(expectedHashB64)
	if err != nil || len(expectedHash) != 32 {
		t.Fatalf("invalid expectedHashB64: %v", err)
	}
	d := &webtransport.Dialer{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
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
	rsp, sess, err := d.Dial(ctx, wtURL, headers)
	return d, rsp, sess, err
}

func waitForZeroWTSessions(t *testing.T, srv *WebTransportV8Server) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if srv.SessionCount() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for WebTransport SessionCount() == 0 (still %d)", srv.SessionCount())
}

func TestCauchyFEC_MDSAndAdaptiveController(t *testing.T) {
	for a := 1; a < 256; a++ {
		if gfMul(byte(a), gfInv(byte(a))) != 1 {
			t.Fatalf("gfMul(%d, gfInv(%d)) != 1", a, a)
		}
	}

	ctrl := NewAdaptiveFECController(AdaptiveFECConfig{})
	// Clean regime: P-frame gets 0 parity (0% overhead), IDR gets 1 parity.
	if _, m := ctrl.ComputeShards(10, FECFrameNormal); m != 0 {
		t.Fatalf("clean normal frame parity = %d, want 0", m)
	}
	if _, m := ctrl.ComputeShards(10, FECFrameIDR); m != 1 {
		t.Fatalf("clean IDR frame parity = %d, want 1", m)
	}

	// Fast 1-frame bursty attack.
	ctrl.RecordFeedback(FECFeedback{
		FrameID:    1,
		ShardsSent: 20,
		ShardsLost: 4,
		MaxBurst:   3,
		RTTMs:      35,
	})
	if st := ctrl.Stats(); st.Regime != FECRegimeBursty {
		t.Fatalf("expected FECRegimeBursty after 20%% burst loss, got %s", st.Regime)
	}

	rng := rand.New(rand.NewSource(20261227))
	reasm := NewStripeReassembler()
	for f := uint32(1); f <= 20; f++ {
		isKey := f%5 == 1
		bodyLen := 6000
		if isKey {
			bodyLen = 44_000
		}
		raw := makeRandomGPUWireFrame(rng, 1, f, isKey, bodyLen)
		class := FECFrameNormal
		if isKey {
			class = FECFrameIDR
		}
		pkts, plan, err := ctrl.EncodeFrameInterleaved(raw, 1, f, class)
		if err != nil {
			t.Fatalf("frame %d EncodeFrameInterleaved failed: %v", f, err)
		}
		if plan.ParityShards == 0 {
			t.Fatalf("frame %d expected parity shards in bursty regime", f)
		}

		// Drop 20% of shards per block (within m) and shuffle arrival order.
		byBlock := make(map[int][][]byte)
		blockM := make(map[int]int)
		for _, pkt := range pkts {
			if len(pkt) > UDPFECMaxPacketBytes {
				t.Fatalf("datagram %d B exceeds MTU %d B", len(pkt), UDPFECMaxPacketBytes)
			}
			hdr, _, err := DecodeStripeHeader(pkt)
			if err != nil {
				t.Fatalf("DecodeStripeHeader: %v", err)
			}
			byBlock[hdr.BlockIdx()] = append(byBlock[hdr.BlockIdx()], pkt)
			blockM[hdr.BlockIdx()] = int(hdr.M)
		}
		var surviving [][]byte
		for bIdx, bPkts := range byBlock {
			dropCount := min(blockM[bIdx], max(1, (len(bPkts)+4)/5))
			for i, pkt := range bPkts {
				if (i+bIdx+int(f))%len(bPkts) < dropCount {
					continue
				}
				surviving = append(surviving, pkt)
			}
		}
		rng.Shuffle(len(surviving), func(i, j int) { surviving[i], surviving[j] = surviving[j], surviving[i] })

		var assembled []byte
		for _, pkt := range surviving {
			out, _, done, err := reasm.Ingest(pkt)
			if err != nil {
				t.Fatalf("frame %d reasm.Ingest: %v", f, err)
			}
			if done {
				assembled = out
			}
		}
		if !bytes.Equal(assembled, raw) {
			t.Fatalf("frame %d bit-exact mismatch under 20%% loss", f)
		}
	}

	// 30 clean ACKs decay controller smoothly back to clean regime.
	for i := uint32(2); i <= 35; i++ {
		ctrl.RecordAck(i, 12, 10)
	}
	if st := ctrl.Stats(); st.Regime != FECRegimeClean {
		t.Fatalf("expected FECRegimeClean after 30+ clean frames, got %s", st.Regime)
	}
}

func TestCauchyFEC_CrossLanguageParityWithEmbeddedBloodWasm(t *testing.T) {
	wasmPath, err := filepath.Abs(filepath.Join("webui", "pulse-fec.wasm"))
	if err != nil {
		t.Fatalf("abs wasm path: %v", err)
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node unavailable: %v", err)
	}

	rng := rand.New(rand.NewSource(991122))
	data := make([]byte, 5317)
	for i := range data {
		data[i] = byte(rng.Intn(256))
	}
	const k, m = 5, 3
	parity, shardLen, err := CauchyEncodeParity(data, k, m)
	if err != nil {
		t.Fatalf("CauchyEncodeParity: %v", err)
	}
	shards := make([]byte, (k+m)*shardLen)
	copy(shards[:len(data)], data)
	copy(shards[k*shardLen:], parity)

	// Erase 3 data shards (0, 2, 4) and recover using parity shards (5, 6, 7).
	const mask uint32 = (1 << 1) | (1 << 3) | (1 << 5) | (1 << 6) | (1 << 7)
	goRec, err := CauchyRecover(shards, mask, shardLen, k, m)
	if err != nil {
		t.Fatalf("Go CauchyRecover: %v", err)
	}
	if !bytes.Equal(goRec[:len(data)], data) {
		t.Fatalf("Go CauchyRecover mismatch")
	}

	reqJSON, err := json.Marshal(map[string]any{
		"wasm_path":    wasmPath,
		"data_b64":     base64.StdEncoding.EncodeToString(data),
		"shards_b64":   base64.StdEncoding.EncodeToString(shards),
		"mask":         mask,
		"shard_len":    shardLen,
		"k":            k,
		"m":            m,
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	jsScript := `
const fs = require('fs');
(async () => {
  const input = JSON.parse(fs.readFileSync(0, 'utf8'));
  const wasmBytes = fs.readFileSync(input.wasm_path);
  const { instance } = await WebAssembly.instantiate(wasmBytes, {});
  const ex = instance.exports;
  if (typeof ex.__wasm_call_ctors === 'function') ex.__wasm_call_ctors();

  const data = Buffer.from(input.data_b64, 'base64');
  const shards = Buffer.from(input.shards_b64, 'base64');
  const parityLen = input.m * input.shard_len;
  const outBytes = input.k * input.shard_len;

  const dPtr = ex.blood_alloc(Math.max(data.length, 16), 16) >>> 0;
  const pPtr = ex.blood_alloc(Math.max(parityLen, 16), 16) >>> 0;
  new Uint8Array(ex.memory.buffer, dPtr, data.length).set(data);
  const encRc = Number(ex.pulse_cauchy_encode_parity(dPtr, data.length, input.k >>> 0, input.m >>> 0, pPtr, parityLen));
  const wasmParity = Buffer.from(new Uint8Array(ex.memory.buffer, pPtr, parityLen));
  ex.blood_free(dPtr, Math.max(data.length, 16));
  ex.blood_free(pPtr, Math.max(parityLen, 16));

  const inP = ex.blood_alloc(Math.max(shards.length, 16), 16) >>> 0;
  const outP = ex.blood_alloc(Math.max(outBytes, 16), 16) >>> 0;
  new Uint8Array(ex.memory.buffer, inP, shards.length).set(shards);
  const recRc = Number(ex.pulse_cauchy_recover(inP, shards.length, input.mask >>> 0, input.shard_len >>> 0, input.k >>> 0, input.m >>> 0, outP, outBytes));
  const wasmRec = Buffer.from(new Uint8Array(ex.memory.buffer, outP, outBytes));
  ex.blood_free(inP, Math.max(shards.length, 16));
  ex.blood_free(outP, Math.max(outBytes, 16));

  process.stdout.write(JSON.stringify({
    enc_rc: encRc,
    rec_rc: recRc,
    parity_b64: wasmParity.toString('base64'),
    recover_b64: wasmRec.toString('base64'),
  }));
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", jsScript)
	cmd.Stdin = bytes.NewReader(reqJSON)
	outRaw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node pulse-fec.wasm parity failed: %v\n%s", err, string(outRaw))
	}
	var resp struct {
		EncRC      int    `json:"enc_rc"`
		RecRC      int    `json:"rec_rc"`
		ParityB64  string `json:"parity_b64"`
		RecoverB64 string `json:"recover_b64"`
	}
	if err := json.Unmarshal(outRaw, &resp); err != nil {
		t.Fatalf("unmarshal wasm output: %v (%s)", err, string(outRaw))
	}
	if resp.EncRC != len(parity) || resp.RecRC != len(goRec) {
		t.Fatalf("unexpected wasm return codes: enc=%d (want %d) rec=%d (want %d)", resp.EncRC, len(parity), resp.RecRC, len(goRec))
	}
	wasmParity, _ := base64.StdEncoding.DecodeString(resp.ParityB64)
	wasmRec, _ := base64.StdEncoding.DecodeString(resp.RecoverB64)
	if !bytes.Equal(wasmParity, parity) {
		t.Fatalf("WASM vs Go Cauchy encode parity mismatch")
	}
	if !bytes.Equal(wasmRec, goRec) {
		t.Fatalf("WASM vs Go Cauchy recovery mismatch (wasm=%d B, go=%d B)", len(wasmRec), len(goRec))
	}
}

func TestWebTransport_CertMetadataAndAuth401(t *testing.T) {
	const secret = "wt-test-secret-token-1234567890ab"
	auth := NewTokenAuth(secret, "flag")

	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr: "127.0.0.1:0",
		Auth:       auth,
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	leaf := srv.CertLeaf()
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() || leaf.IsCA {
		t.Fatalf("expected non-CA ECDSA P-256 leaf cert")
	}
	if d := leaf.NotAfter.Sub(leaf.NotBefore); d <= 0 || d > WebTransportMaxCertValidity {
		t.Fatalf("cert validity %v exceeds W3C 14d ceiling", d)
	}

	// Verify /wt-info response shape.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18774/wt-info", nil)
	req.Host = "127.0.0.1:18774"
	srv.HandleWTInfo(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/wt-info status = %d, want 200", rec.Code)
	}
	var info WebTransportInfoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("unmarshal /wt-info: %v", err)
	}
	if !info.Enabled || info.Hash != srv.CertHashSHA256Base64() || info.Port != srv.Port() || info.Token != secret {
		t.Fatalf("unexpected /wt-info: %+v", info)
	}

	// Unauthenticated QUIC /wt dial MUST be rejected with 401 Unauthorized.
	d, rsp, sess, err := dialGPUWebTransport(t, info.URL, info.Hash, nil)
	if sess != nil {
		_ = sess.CloseWithError(0, "unexpected")
	}
	defer d.Close()
	if err == nil {
		t.Fatalf("expected unauthenticated QUIC /wt dial to fail")
	}
	if rsp != nil && rsp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated QUIC /wt status = %d, want 401", rsp.StatusCode)
	}
	waitForZeroWTSessions(t, srv)
}

func TestWebTransport_LoopbackQUIC_HEVC444_20PctLoss_AndScrollAck(t *testing.T) {
	const secret = "quic-loopback-secret-0123456789ab"
	auth := NewTokenAuth(secret, "flag")
	host := newMockWTTransportHost()
	recInj := &recordingInputInjector{}

	var ctrlMu sync.Mutex
	ctrlSeen := make(map[string]int)

	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:      "127.0.0.1:0",
		Auth:            auth,
		Host:            host,
		Injector:        recInj,
		InitialLossRate: 0.20,
		PacerConfig: PacerConfig{
			FPS:          60,
			TargetSpread: 2500 * time.Microsecond,
		},
		OnControlEvent: func(_ uint64, raw []byte) {
			var p wtTypeProbe
			if json.Unmarshal(raw, &p) == nil {
				ctrlMu.Lock()
				ctrlSeen[p.Type]++
				ctrlMu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	wtURL := srv.URL("127.0.0.1") + "?token=" + secret
	dialer, rsp, clientSess, err := dialGPUWebTransport(t, wtURL, srv.CertHashSHA256Base64(), nil)
	if err != nil || rsp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated QUIC /wt dial failed: err=%v rsp=%v", err, rsp)
	}

	// Accept dedicated server-opened bidi control stream.
	ctrlCtx, ctrlCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctrlCancel()
	ctrlStream, err := clientSess.AcceptStream(ctrlCtx)
	if err != nil {
		_ = clientSess.CloseWithError(0, "abort")
		dialer.Close()
		t.Fatalf("AcceptStream(control) failed: %v", err)
	}
	ctrlReader := bufio.NewReader(ctrlStream)

	// 1. Verify hello message carries Retina HEVC 4:4:4 metadata.
	helloLine, err := ctrlReader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read hello failed: %v", err)
	}
	var hello WebTransportV8HelloMessage
	if err := json.Unmarshal(bytes.TrimSpace(helloLine), &hello); err != nil {
		t.Fatalf("unmarshal hello: %v (%q)", err, string(helloLine))
	}
	if hello.Type != "hello" || hello.Chroma != "444" || hello.W != 3024 || hello.H != 1964 || hello.Transport != "webtransport-h3-quic" {
		t.Fatalf("unexpected WT hello: %+v", hello)
	}

	// 2. Broadcast Retina HEVC 4:4:4 frames over QUIC datagrams with 0x53 Adaptive Cauchy FEC
	//    and recover bit-exact 0x06 packets under deterministic 20% datagram loss!
	rng := rand.New(rand.NewSource(20261227))
	keyRaw := makeRandomGPUWireFrame(rng, 1, 1, true, 36_000)
	deltaRaw := makeRandomGPUWireFrame(rng, 1, 2, false, 10_000)

	srv.BroadcastFrame(keyRaw, 1, true)
	srv.BroadcastFrame(deltaRaw, 1, false)

	reasm := NewStripeReassembler()
	recvCtx, recvCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer recvCancel()

	gotFrames := make(map[uint32][]byte)
	blockSeen := make(map[uint64]int)
	for len(gotFrames) < 2 {
		dgram, err := clientSess.ReceiveDatagram(recvCtx)
		if err != nil {
			t.Fatalf("ReceiveDatagram failed (got %d/2): %v", len(gotFrames), err)
		}
		if len(dgram) > UDPFECMaxPacketBytes {
			t.Fatalf("datagram %d B exceeds MTU %d B", len(dgram), UDPFECMaxPacketBytes)
		}
		hdr, _, err := DecodeStripeHeader(dgram)
		if err != nil {
			t.Fatalf("DecodeStripeHeader: %v", err)
		}
		bKey := (uint64(hdr.FrameID) << 8) | uint64(hdr.BlockIdx())
		seqInBlock := blockSeen[bKey]
		blockSeen[bKey] = seqInBlock + 1
		if seqInBlock%5 == 0 {
			continue // simulate 20% datagram drop
		}
		out, outHdr, done, err := reasm.Ingest(dgram)
		if err != nil {
			t.Fatalf("reasm.Ingest: %v", err)
		}
		if done {
			gotFrames[outHdr.FrameID] = out
		}
	}
	if !bytes.Equal(gotFrames[1], keyRaw) {
		t.Fatalf("keyframe mismatch under 20%% QUIC loss")
	}
	if !bytes.Equal(gotFrames[2], deltaRaw) {
		t.Fatalf("delta mismatch under 20%% QUIC loss")
	}
	if reasm.Stats().FECRecoveredFrames < 2 {
		t.Fatalf("expected Cauchy FEC recovery on both frames, got %+v", reasm.Stats())
	}

	// 3. Verify Scroll Timewarp scrollAck (with rect & moved), ping->pong (scrollAck:true),
	//    forced kf, pause/resume, resize, caps, and fec_feedback over QUIC control stream.
	if _, err := ctrlStream.Write([]byte(`{"t":"wp","x":0.5,"y":0.5,"dx":-10,"dy":120,"scrollSeq":42}` + "\n")); err != nil {
		t.Fatalf("write wp over QUIC failed: %v", err)
	}
	if _, err := ctrlStream.Write([]byte(`{"t":"ping","ts":987654.5}` + "\n")); err != nil {
		t.Fatalf("write ping over QUIC failed: %v", err)
	}
	if _, err := ctrlStream.Write([]byte(`{"t":"kf","force":true}` + "\n")); err != nil {
		t.Fatalf("write kf over QUIC failed: %v", err)
	}
	if _, err := ctrlStream.Write([]byte(`{"t":"pause"}` + "\n")); err != nil {
		t.Fatalf("write pause over QUIC failed: %v", err)
	}
	if _, err := ctrlStream.Write([]byte(`{"t":"resize","w":1280,"h":720}` + "\n")); err != nil {
		t.Fatalf("write resize over QUIC failed: %v", err)
	}
	if _, err := ctrlStream.Write([]byte(`{"t":"caps","h264_444":false,"hevc_444":false}` + "\n")); err != nil {
		t.Fatalf("write caps over QUIC failed: %v", err)
	}
	if _, err := ctrlStream.Write([]byte(`{"t":"resume"}` + "\n")); err != nil {
		t.Fatalf("write resume over QUIC failed: %v", err)
	}
	if _, err := ctrlStream.Write([]byte(`{"t":"fec_feedback","shards_sent":20,"shards_lost":4,"max_burst":2,"rtt_ms":28.5}` + "\n")); err != nil {
		t.Fatalf("write fec_feedback over QUIC failed: %v", err)
	}

	var scrollAck *ScrollAckMessage
	var pongMsg *PongMessage
	for scrollAck == nil || pongMsg == nil {
		line, err := ctrlReader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read control reply over QUIC failed: %v", err)
		}
		trimmed := bytes.TrimSpace(line)
		var probe wtTypeProbe
		if json.Unmarshal(trimmed, &probe) != nil {
			continue
		}
		switch probe.Type {
		case "scrollAck":
			var sa ScrollAckMessage
			if err := json.Unmarshal(trimmed, &sa); err != nil {
				t.Fatalf("unmarshal scrollAck: %v (%q)", err, string(trimmed))
			}
			scrollAck = &sa
		case "pong":
			var pm PongMessage
			if err := json.Unmarshal(trimmed, &pm); err != nil {
				t.Fatalf("unmarshal pong: %v (%q)", err, string(trimmed))
			}
			pongMsg = &pm
		}
	}
	if scrollAck.Type != "scrollAck" || scrollAck.ScrollSeq != 42 || scrollAck.ActualDX != -10 || scrollAck.ActualDY != 120 {
		t.Fatalf("unexpected QUIC scrollAck: %+v", scrollAck)
	}
	if scrollAck.Moved == nil || !*scrollAck.Moved || len(scrollAck.Rect) != 4 || scrollAck.Rect[2] != 3024 || scrollAck.Rect[3] != 1964 {
		t.Fatalf("expected QUIC scrollAck moved=true rect=[0,0,3024,1964], got %+v", scrollAck)
	}
	if pongMsg.TS != 987654.5 || !pongMsg.ScrollAck {
		t.Fatalf("unexpected QUIC pong: %+v", pongMsg)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ctrlMu.Lock()
		ok := ctrlSeen["wp"] >= 1 && ctrlSeen["fec_feedback"] >= 1 && ctrlSeen["kf"] >= 1 && ctrlSeen["resume"] >= 1
		ctrlMu.Unlock()
		if ok && host.keyframeReqs.Load() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if host.keyframeReqs.Load() < 2 {
		t.Fatalf("expected >= 2 keyframe requests (kf + resume) over QUIC, got %d", host.keyframeReqs.Load())
	}

	// 4. Deterministic race-free teardown: close ctrlStream -> close clientSess -> wait for SessionCount() == 0!
	ctrlStream.CancelRead(0)
	_ = ctrlStream.Close()
	_ = clientSess.CloseWithError(0, "test done")
	waitForZeroWTSessions(t, srv)
	dialer.Close()
}

func TestWebTransport_LiveBroadcasterEndToEndQUIC(t *testing.T) {
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:  1280,
		Height: 720,
		FPS:    60,
		Codec:  CodecTypeHEVC,
		Chroma: Chroma444,
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer b.Close()

	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr: "127.0.0.1:0",
		Host:       b,
		PacerConfig: PacerConfig{
			FPS:          60,
			TargetSpread: 2 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()
	b.SetWebTransportServer(srv)

	dialer, rsp, clientSess, err := dialGPUWebTransport(t, srv.URL("127.0.0.1"), srv.CertHashSHA256Base64(), nil)
	if err != nil || rsp.StatusCode != http.StatusOK {
		t.Fatalf("QUIC dial failed: err=%v rsp=%v", err, rsp)
	}

	ctrlCtx, ctrlCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer ctrlCancel()
	ctrlStream, err := clientSess.AcceptStream(ctrlCtx)
	if err != nil {
		_ = clientSess.CloseWithError(0, "abort")
		dialer.Close()
		t.Fatalf("AcceptStream: %v", err)
	}
	if _, err := bufio.NewReader(ctrlStream).ReadBytes('\n'); err != nil {
		t.Fatalf("read hello: %v", err)
	}

	// Receive 3 real broadcaster-emitted frames over QUIC datagrams (0x53 -> 0x06).
	reasm := NewStripeReassembler()
	recvCtx, recvCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer recvCancel()
	frames := 0
	for frames < 3 {
		dgram, err := clientSess.ReceiveDatagram(recvCtx)
		if err != nil {
			t.Fatalf("ReceiveDatagram (frames=%d): %v", frames, err)
		}
		out, _, done, err := reasm.Ingest(dgram)
		if err != nil {
			t.Fatalf("reasm.Ingest: %v", err)
		}
		if done {
			hdr, _, err := DecodeV8Header(out)
			if err != nil || hdr.Width != 1280 || hdr.Height != 720 {
				t.Fatalf("bad reassembled 0x06 frame: hdr=%+v err=%v", hdr, err)
			}
			frames++
		}
	}
	if st := b.Stats(); st.WebTransport == nil || st.WebTransport.ActiveSessions != 1 || st.WebTransport.DatagramsSent == 0 {
		t.Fatalf("unexpected broadcaster WebTransport stats: %+v", st.WebTransport)
	}

	// Clean teardown: close ctrlStream -> close clientSess -> wait for SessionCount() == 0.
	ctrlStream.CancelRead(0)
	_ = ctrlStream.Close()
	_ = clientSess.CloseWithError(0, "done")
	waitForZeroWTSessions(t, srv)
	dialer.Close()
}
