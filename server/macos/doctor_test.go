package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestResolveSubcommand(t *testing.T) {
	cases := []struct {
		args     []string
		wantSub  string
		wantRest int
	}{
		{nil, "serve", 0},
		{[]string{"--demo", "--fps", "60"}, "serve", 3},
		{[]string{"serve", "--demo"}, "serve", 1},
		{[]string{"doctor", "--wt-port", "0"}, "doctor", 2},
		{[]string{"version"}, "version", 0},
		{[]string{"--version"}, "version", 0},
		{[]string{"help"}, "help", 0},
	}
	for _, tc := range cases {
		sub, rest := resolveSubcommand(tc.args)
		if sub != tc.wantSub || len(rest) != tc.wantRest {
			t.Fatalf("resolveSubcommand(%v) = (%q, %v), want (%q, len=%d)", tc.args, sub, rest, tc.wantSub, tc.wantRest)
		}
	}
}

func TestPulseVersionAndDoctorOffscreen(t *testing.T) {
	v := FormatVersionString()
	if !strings.Contains(v, PulseVersion) || !strings.Contains(v, "0x53") {
		t.Fatalf("unexpected version string: %q", v)
	}

	var buf bytes.Buffer
	rc := runDoctorCmd([]string{"--wt-port", "0"}, &buf)
	out := buf.String()
	t.Log("\n" + out)
	if rc != 0 {
		t.Fatalf("runDoctorCmd(--wt-port 0) exited %d, want 0", rc)
	}
	for _, needle := range []string{
		"Pulse GPU Doctor",
		"Display Retina Resolution",
		"HTTP/3 WebTransport QUIC UDP",
		"STUN / NAT Traversal",
		"Embedded Blood Cauchy FEC WASM",
		"12657 B",
	} {
		if !strings.Contains(out, needle) {
			t.Fatalf("doctor report missing %q:\n%s", needle, out)
		}
	}
}
