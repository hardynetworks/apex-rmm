// apex-hwenc-test checks the GPU H.264 encoder that Apex RMM's remote control uses: whether one
// is found, whether it opens, how fast it encodes, whether it follows bitrate changes and
// keyframe requests, and whether its output is valid. It writes the video to a file you can play
// (VLC, or ffplay) to look at the quality.
//
//	apex-hwenc-test                 synthetic test pattern, 1920x1080
//	apex-hwenc-test -screen         your own screen for 10 seconds (move windows around)
//	apex-hwenc-test -size 2560x1440 -fps 60 -mbps 8
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/hardynetworks/apex-rmm/internal/agent/desktop"
)

func main() {
	size := flag.String("size", "1920x1080", "picture size for the test pattern")
	fps := flag.Float64("fps", 60, "frame rate")
	mbps := flag.Float64("mbps", 6, "starting bitrate in Mbit/s")
	frames := flag.Int("frames", 600, "frames to encode")
	screen := flag.Bool("screen", false, "encode the real screen instead of a test pattern")
	out := flag.String("o", "apex-hwenc-test.h264", "output file (raw H.264)")
	flag.Parse()

	fmt.Printf("Apex RMM hardware encoder test — %s/%s, %d CPUs\n\n", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	name, err := desktop.HardwareEncoder()
	if err != nil {
		fail("No hardware encoder: %v", err)
	}
	fmt.Printf("Found:      %s\n", name)

	var w, h int
	var scr desktop.Screen
	if *screen {
		if scr, err = desktop.OpenScreen(); err != nil {
			fail("Can't capture the screen: %v", err)
		}
		defer scr.Close()
		f, err := scr.Capture()
		for i := 0; f == nil && err == nil && i < 50; i++ {
			time.Sleep(20 * time.Millisecond)
			f, err = scr.Capture()
		}
		if f == nil {
			fail("Screen capture returned nothing: %v", err)
		}
		w, h = f.W, f.H
		*frames = int(*fps * 10)
		fmt.Printf("Screen:     %dx%d — move some windows around for the next 10 seconds\n", w, h)
	} else if _, err := fmt.Sscanf(*size, "%dx%d", &w, &h); err != nil {
		fail("bad -size %q", *size)
	}

	t0 := time.Now()
	enc, err := desktop.NewHardwareEncoder(w, h, int(*mbps*1e6), *fps)
	if err != nil {
		fail("The encoder didn't open: %v", err)
	}
	defer enc.Close()
	ew, eh := enc.Size()
	fmt.Printf("Opened:     %s, %dx%d in %v\n", enc.Name(), ew, eh, time.Since(t0).Round(time.Millisecond))

	file, err := os.Create(*out)
	if err != nil {
		fail("%v", err)
	}
	defer file.Close()

	pattern := &desktop.Frame{W: w, H: h, Stride: w * 4, Pix: make([]byte, w*h*4)}
	interval := time.Duration(float64(time.Second) / *fps)
	var (
		times                  []time.Duration
		sizes                  []int
		keys, empty, sps       int
		keyAt                  []int
		bytesA, bytesB         int // before / after the bitrate drop
		framesA, framesB       int
		profile                byte
		badStream              string
		forceAt, dropAt, total = *frames / 2, *frames * 2 / 3, 0
	)
	start := time.Now()
	for i := 0; i < *frames; i++ {
		var f *desktop.Frame
		if scr != nil {
			if f, err = scr.Capture(); err != nil {
				fail("capture: %v", err)
			}
			if f == nil {
				f = pattern // unchanged: re-encode the last one
			} else {
				pattern = f
			}
		} else {
			drawPattern(pattern, i)
			f = pattern
		}
		if i == forceAt {
			enc.ForceKeyframe()
		}
		if i == dropAt {
			enc.SetRate(int(*mbps*1e6/4), *fps)
		}
		ts := time.Now()
		data, key, err := enc.Encode(f, int64(i)*1000/int64(*fps))
		d := time.Since(ts)
		if err != nil {
			fail("Encode failed at frame %d: %v", i, err)
		}
		times = append(times, d)
		if data == nil {
			empty++
		} else {
			file.Write(data)
			sizes = append(sizes, len(data))
			total += len(data)
			if i < dropAt {
				bytesA += len(data)
				framesA++
			} else if i > dropAt+int(*fps/2) {
				bytesB += len(data)
				framesB++
			}
			if !(len(data) > 4 && data[0] == 0 && data[1] == 0 && (data[2] == 1 || data[3] == 1)) && badStream == "" {
				badStream = fmt.Sprintf("frame %d doesn't start with a start code", i)
			}
			if key {
				keys++
				keyAt = append(keyAt, i)
			}
			if p := spsProfile(data); p != 0 {
				sps++
				profile = p
			}
		}
		if scr != nil {
			time.Sleep(time.Until(start.Add(time.Duration(i+1) * interval)))
		}
	}
	elapsed := time.Since(start)

	sorted := append([]time.Duration(nil), times...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a] < sorted[b] })
	var sum time.Duration
	for _, t := range times {
		sum += t
	}
	avg := sum / time.Duration(len(times))
	fmt.Printf("Frames:     %d in, %d out, %d empty (encoder still working on them)\n", len(times), len(sizes), empty)
	fmt.Printf("Encode:     avg %.2f ms, p95 %.2f ms, max %.2f ms  → up to %.0f fps\n",
		ms(avg), ms(sorted[len(sorted)*95/100]), ms(sorted[len(sorted)-1]), float64(time.Second)/float64(avg))
	if scr != nil {
		fmt.Printf("Real time:  %.1f fps over %v\n", float64(len(times))/elapsed.Seconds(), elapsed.Round(time.Millisecond))
	}
	rate := func(b, n int) float64 {
		if n == 0 {
			return 0
		}
		return float64(b) * 8 * *fps / float64(n) / 1e6
	}
	fmt.Printf("Bitrate:    %.2f Mbit/s asked → %.2f Mbit/s; after dropping to %.2f → %.2f Mbit/s\n", *mbps, rate(bytesA, framesA), *mbps/4, rate(bytesB, framesB))
	fmt.Printf("Keyframes:  %d at frames %v (asked for one at 0 and %d)\n", keys, firstN(keyAt, 8), forceAt)
	fmt.Printf("Headers:    %d SPS, profile %d (%s)\n", sps, profile, map[byte]string{66: "baseline", 77: "main", 100: "high"}[profile])
	fmt.Printf("Output:     %s (%.1f MB) — play it with VLC or ffplay to check the picture\n\n", *out, float64(total)/1e6)

	var problems []string
	if badStream != "" {
		problems = append(problems, "output isn't an H.264 byte stream: "+badStream)
	}
	if len(keyAt) == 0 || keyAt[0] > 2 {
		problems = append(problems, "the first frame isn't a keyframe")
	}
	if !contains(keyAt, forceAt, 3) {
		problems = append(problems, "the forced keyframe didn't come")
	}
	if sps == 0 {
		problems = append(problems, "no SPS in the stream")
	}
	if !*screen && rate(bytesB, framesB) > rate(bytesA, framesA)*0.6 {
		problems = append(problems, "the bitrate didn't drop when asked")
	}
	if len(problems) == 0 {
		fmt.Println("RESULT: PASS")
	} else {
		fmt.Println("RESULT: PROBLEMS\n  - " + strings.Join(problems, "\n  - "))
	}
	pause()
}

// pause keeps the console window open when the program was started by double-clicking it.
func pause() {
	if runtime.GOOS == "windows" {
		fmt.Println("\nPress Enter to close.")
		fmt.Scanln()
	}
}

// drawPattern draws something like a desktop: text-like stripes that scroll, plus a moving
// coloured box, so the encoder has both fine detail and motion.
func drawPattern(f *desktop.Frame, n int) {
	for y := 0; y < f.H; y++ {
		row := f.Pix[y*f.Stride:]
		line := (y + n*4) / 18
		textRow := (y+n*4)%18 < 12
		for x := 0; x < f.W; x++ {
			c := byte(240)
			if textRow && x > 40 && x < f.W-200 && ((x/7+line*13)%11 < 6) && ((x*31+y*17+line)%5 < 3) {
				c = 30
			}
			row[x*4], row[x*4+1], row[x*4+2], row[x*4+3] = c, c, c, 255
		}
	}
	bx, by := (n*9)%(f.W-200), f.H/2+int(float64(f.H/4)*sinish(n))
	for y := max(0, by); y < min(f.H, by+150); y++ {
		for x := bx; x < bx+200; x++ {
			p := f.Pix[y*f.Stride+x*4:]
			p[0], p[1], p[2] = 200, byte(n*3), 40
		}
	}
}

func sinish(n int) float64 {
	t := float64(n%120)/60 - 1 // -1..1
	return t * (1 - abs(t)) * 2
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func spsProfile(b []byte) byte {
	for i := 0; i+4 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 && b[i+3]&31 == 7 {
			return b[i+4]
		}
	}
	return 0
}

func contains(list []int, v, slack int) bool {
	for _, x := range list {
		if x >= v && x <= v+slack {
			return true
		}
	}
	return false
}

func firstN(v []int, n int) []int {
	if len(v) > n {
		return v[:n]
	}
	return v
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func fail(format string, a ...any) {
	fmt.Printf("\nRESULT: FAIL — "+format+"\n", a...)
	pause()
	os.Exit(1)
}
