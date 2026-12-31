package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"pulse-linux-gpu/gpu"
)

func TestCLIDoctorVersionAndSelftest(t *testing.T) {
	var out, errBuf bytes.Buffer

	if code := runCLI([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exit = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "pulse-linux-gpu") || !strings.Contains(out.String(), "0x06") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"doctor", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("doctor --json exit = %d, stderr=%s", code, errBuf.String())
	}
	var caps gpu.GPUCapabilities
	if err := json.Unmarshal(out.Bytes(), &caps); err != nil {
		t.Fatalf("doctor json invalid: %v\nraw=%s", err, out.String())
	}
	if len(caps.CaptureBackends) < 2 || len(caps.EncoderBackends) < 3 {
		t.Fatalf("unexpected probe counts: capture=%d encoder=%d", len(caps.CaptureBackends), len(caps.EncoderBackends))
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"doctor"}, &out, &errBuf); code != 0 {
		t.Fatalf("doctor table exit = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "CAPTURE BACKENDS") || !strings.Contains(out.String(), "ENCODER BACKENDS") {
		t.Fatalf("unexpected doctor table:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"selftest", "--frames", "12", "--codec", "hevc", "--chroma", "444", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("selftest exit = %d, stderr=%s", code, errBuf.String())
	}
	var st selftestResult
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("selftest json invalid: %v\nraw=%s", err, out.String())
	}
	if !st.Pass || st.FramesProcessed != 12 || st.ZeroCopyFrames != 12 || !st.ParamSets.HasIDR {
		t.Fatalf("unexpected selftest result: %+v", st)
	}
	if st.CodecString != "hvc1.4.10.L123.90" || st.ParamSets.ChromaFormatIDC != 3 {
		t.Fatalf("expected HEVC 4:4:4 L123 with chroma_format_idc=3, got %+v", st)
	}
}
