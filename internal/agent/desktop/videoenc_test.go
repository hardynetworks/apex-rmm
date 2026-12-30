package desktop

import (
	"bytes"
	"fmt"
	"os"
	"testing"
)

func TestNV12MatchesI420(t *testing.T) {
	w, h := 64, 34
	f := &Frame{W: w, H: h, Stride: w * 4, Pix: make([]byte, w*h*4)}
	for i := range f.Pix {
		f.Pix[i] = byte(i*7 + i/13)
	}
	i420 := make([]byte, w*h*3/2)
	bgraToI420(f, i420, w, h)
	stride := w + 16
	y := make([]byte, stride*h)
	uv := make([]byte, stride*h/2)
	bgraToNV12(f, y, uv, w, h, stride)
	for r := 0; r < h; r++ {
		if !bytes.Equal(y[r*stride:r*stride+w], i420[r*w:r*w+w]) {
			t.Fatalf("Y row %d differs", r)
		}
	}
	U, V := i420[w*h:w*h+w*h/4], i420[w*h+w*h/4:]
	for r := 0; r < h/2; r++ {
		for c := 0; c < w/2; c++ {
			if uv[r*stride+2*c] != U[r*w/2+c] || uv[r*stride+2*c+1] != V[r*w/2+c] {
				t.Fatalf("chroma (%d,%d) differs", c, r)
			}
		}
	}
}

func TestExpGolomb(t *testing.T) {
	w := &bitWriter{}
	w.ue(0)  // 1
	w.ue(1)  // 010
	w.ue(2)  // 011
	w.ue(3)  // 00100
	w.se(-1) // ue(2) = 011
	w.se(1)  // ue(1) = 010
	got := w.trailing()
	// 1 010 011 00100 011 010 1(stop) + pad → 1010 0110 0100 0110 1010 0000
	want := []byte{0xa6, 0x46, 0xa0}
	if !bytes.Equal(got, want) {
		t.Fatalf("got % x, want % x", got, want)
	}
}

func TestEmulationPrevention(t *testing.T) {
	got := nal(3, 7, []byte{0, 0, 1, 0, 0, 0, 5})
	want := []byte{0, 0, 0, 1, 0x67, 0, 0, 3, 1, 0, 0, 3, 0, 5}
	if !bytes.Equal(got, want) {
		t.Fatalf("got % x, want % x", got, want)
	}
}

// TestHeaders writes an SPS/PPS pair for 1920x1080 so ffmpeg can check it (set APEX_HDR_OUT).
func TestHeaders(t *testing.T) {
	for _, prof := range []int{66, 77, 100} {
		p := h264Params{profile: prof, level: h264Level(120*68, 60), mbW: 120, mbH: 68, cropB: 4, log2MaxFrameN: 8,
			cabac: prof != 66, picInitQP: 26, maxRefFrames: 1, deblockControl: true}
		hdr := append(p.sps(), p.pps()...)
		if nalTypes(hdr) != 1<<nalSPS|1<<nalPPS {
			t.Fatalf("nal types %b", nalTypes(hdr))
		}
		if out := os.Getenv("APEX_HDR_OUT"); out != "" {
			os.WriteFile(fmt.Sprintf("%s-%d.h264", out, prof), hdr, 0o644)
		}
	}
	if h264Level(120*68, 60) != 42 || h264Level(240*135, 30) != 51 {
		t.Fatal("level")
	}
}

func TestNalUnits(t *testing.T) {
	b := []byte{0, 0, 0, 1, 0x67, 1, 2, 0, 0, 1, 0x68, 3, 0, 0, 0, 1, 0x65, 9}
	var types []byte
	nalUnits(b, func(n []byte) { types = append(types, n[0]&31) })
	if !bytes.Equal(types, []byte{7, 8, 5}) || !isAnnexB(b) {
		t.Fatalf("types %v", types)
	}
}
