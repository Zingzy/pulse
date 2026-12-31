package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"pulse-linux-gpu/gpu"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}

	switch args[0] {
	case "doctor":
		return runDoctorCmd(args[1:], stdout, stderr)
	case "version", "-v", "--version":
		fmt.Fprintln(stdout, gpu.FormatVersionString())
		return 0
	case "selftest":
		return runSelftestCmd(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "pulse-linux-gpu: unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, "Pulse Linux GPU Host (%s)\n\n", gpu.PulseLinuxVersion)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  pulse-linux-gpu doctor [--json]                         Probe NVENC, VAAPI, PipeWire DMA-BUF, and X11 SHM")
	fmt.Fprintln(w, "  pulse-linux-gpu version                                 Print version and wire 0x06 / Linux GPU backend info")
	fmt.Fprintln(w, "  pulse-linux-gpu selftest [--frames N] [--codec h264|hevc] [--chroma 444|420]")
	fmt.Fprintln(w, "                                                          Verify zero-copy DMA-BUF -> Annex-B -> 0x06 pipeline")
}

func runDoctorCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "output structured GPUCapabilities JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	caps := gpu.ProbeLinuxGPU()
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(caps); err != nil {
			fmt.Fprintf(stderr, "doctor json encode error: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprint(stdout, gpu.FormatCapabilitiesTable(caps))
	return 0
}

func parseCodecArg(raw string) gpu.FrameCodec {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hevc", "h265", "h.265":
		return gpu.CodecTypeHEVC
	default:
		return gpu.CodecTypeH264
	}
}

func parseChromaArg(raw string) gpu.ChromaMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "420", "4:2:0":
		return gpu.Chroma420
	default:
		return gpu.Chroma444
	}
}

type selftestResult struct {
	Pass            bool                `json:"pass"`
	Codec           gpu.FrameCodec      `json:"codec"`
	Chroma          gpu.ChromaMode      `json:"chroma"`
	CodecString     string              `json:"codec_string"`
	Profile         string              `json:"profile"`
	FramesProcessed int                 `json:"frames_processed"`
	ZeroCopyFrames  int                 `json:"zero_copy_frames"`
	Keyframes       int                 `json:"keyframes"`
	TotalWireBytes  int                 `json:"total_wire_bytes"`
	NVENCPlanOK     bool                `json:"nvenc_plan_ok"`
	VAAPIPlanOK     bool                `json:"vaapi_plan_ok"`
	ParamSets       gpu.AnnexBParamSets `json:"param_sets"`
}

func runSelftestCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("selftest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	frames := fs.Int("frames", 30, "number of synthetic zero-copy DMA-BUF frames to process")
	codecArg := fs.String("codec", "h264", "codec to test (h264 or hevc)")
	chromaArg := fs.String("chroma", "444", "chroma subsampling (444 or 420)")
	width := fs.Int("width", 1920, "frame width")
	height := fs.Int("height", 1080, "frame height")
	fps := fs.Int("fps", 60, "target fps")
	jsonOut := fs.Bool("json", false, "output JSON selftest result")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	codec := parseCodecArg(*codecArg)
	chroma := parseChromaArg(*chromaArg)

	cfg := gpu.EncoderConfig{
		Width:          *width,
		Height:         *height,
		FPS:            *fps,
		Codec:          codec,
		Chroma:         chroma,
		BitrateKbps:    8000,
		MaxBitrateKbps: 12000,
		BaseCRF:        18.0,
		LowLatency:     true,
		PreferLowPower: true,
		ZeroCopyDMABuf: true,
	}

	if _, err := gpu.BuildNVENCProfilePlan(cfg); err != nil {
		fmt.Fprintf(stderr, "selftest: NVENC plan failed: %v\n", err)
		return 1
	}
	if _, err := gpu.BuildVAAPIEncodePlan(cfg); err != nil {
		fmt.Fprintf(stderr, "selftest: VAAPI plan failed: %v\n", err)
		return 1
	}

	fourcc := gpu.DRMFormatXRGB8888
	if chroma == gpu.Chroma420 {
		fourcc = gpu.DRMFormatNV12
	}
	cap := gpu.NewSyntheticDMABufCapturer(*width, *height, *fps, fourcc, gpu.DRMFormatModLinear)
	enc, err := gpu.NewSyntheticAnnexBEncoder(cfg, "linux-gpu-selftest")
	if err != nil {
		fmt.Fprintf(stderr, "selftest: encoder init failed: %v\n", err)
		return 1
	}
	defer func() { _ = enc.Close() }()

	rep, err := gpu.RunZeroCopyPipeline(cap, enc, codec, 1, *frames)
	if err != nil {
		fmt.Fprintf(stderr, "selftest: pipeline failed: %v\n", err)
		return 1
	}
	if cap.EmittedCount() != cap.ReleasedCount() {
		fmt.Fprintf(stderr, "selftest: DMA-BUF leak detected (emitted=%d released=%d)\n",
			cap.EmittedCount(), cap.ReleasedCount())
		return 1
	}

	res := selftestResult{
		Pass:            true,
		Codec:           codec,
		Chroma:          chroma,
		CodecString:     rep.CodecString,
		Profile:         rep.ProfileString,
		FramesProcessed: rep.FramesProcessed,
		ZeroCopyFrames:  rep.ZeroCopyFrames,
		Keyframes:       rep.Keyframes,
		TotalWireBytes:  rep.TotalWireBytes,
		NVENCPlanOK:     true,
		VAAPIPlanOK:     true,
		ParamSets:       rep.ParamSets,
	}

	if *jsonOut {
		j := json.NewEncoder(stdout)
		j.SetIndent("", "  ")
		if err := j.Encode(res); err != nil {
			fmt.Fprintf(stderr, "selftest json error: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(
		stdout,
		"SELFTEST PASS: %s (%s) %dx%d@%d | frames=%d zero_copy=%d keyframes=%d wire_bytes=%d released=%d/%d\n",
		res.CodecString,
		res.Profile,
		*width,
		*height,
		*fps,
		res.FramesProcessed,
		res.ZeroCopyFrames,
		res.Keyframes,
		res.TotalWireBytes,
		cap.ReleasedCount(),
		cap.EmittedCount(),
	)
	return 0
}
