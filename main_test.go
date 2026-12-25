package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseArgs(t *testing.T) {
	o, files, err := parseArgs([]string{"a.mp4", "-size", "8", "b.mp4", "--mute", "--", "-c.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.mp4", "b.mp4", "-c.mp4"}; !reflect.DeepEqual(files, want) {
		t.Errorf("files = %q, want %q", files, want)
	}
	if o.limit != 8*mib || !o.mute {
		t.Errorf("limit = %d, mute = %v", o.limit, o.mute)
	}
	for _, bad := range []string{
		"", "a -tier gold", "a -size -1", "a -size x", "a -codec mpeg2", "a -quality ok",
		"a -down 0.5", "a -down 2 -res 720", "a -from 5 -to 3", "a -to 5 -len 3",
		"a b -o c.mp4", "a -nope", "a -to 0", "a -len 0", "a -down NaN",
	} {
		if _, _, err := parseArgs(strings.Fields(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestParseUnits(t *testing.T) {
	for in, want := range map[string]int64{"8": 8 * mib, "500k": 500 * 1024, "10MB": 10 * mib, "1.5GiB": 1536 * mib} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v", in, got, err)
		}
	}
	for in, want := range map[string]float64{"90": 90, "1:30.5": 90.5, "1:02:03": 3723} {
		if got, err := parseTime(in); err != nil || got != want {
			t.Errorf("parseTime(%q) = %g, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "x", "-5", "1:2:3:4", "NaN"} {
		if _, err := parseTime(bad); err == nil {
			t.Errorf("parseTime(%q) was accepted", bad)
		}
	}
}

func TestWizard(t *testing.T) {
	args, err := wizard(strings.NewReader("'my clip.mp4'\n8\n\n0:10\n\n"))
	want := []string{"-size", "8", "-from", "0:10", "--", "my clip.mp4"}
	if err != nil || !reflect.DeepEqual(args, want) {
		t.Errorf("got %q, %v", args, err)
	}
}

func TestPlan(t *testing.T) {
	m := &media{width: 1080, height: 1920, fps: 60, videoKbps: 20000, codec: "h264"}
	last := 1 << 30
	for _, seconds := range []float64{10, 60, 300, 1200, 3600} {
		o := &options{limit: 20 * mib, codec: "h264", quality: "balanced", down: 1}
		p, err := makePlan(o, m, seconds, 0)
		if err != nil {
			t.Fatal(err)
		}
		if p.width >= p.height || p.width%2+p.height%2 != 0 || p.width > last {
			t.Errorf("%gs: bad size %dx%d", seconds, p.width, p.height)
		}
		if p.videoKbps*125*seconds > float64(o.limit) || p.videoKbps > m.videoKbps {
			t.Errorf("%gs: %g kbps is too much", seconds, p.videoKbps)
		}
		last = p.width
	}
	o := &options{limit: mib, codec: "h264", down: 1}
	if _, err := makePlan(o, m, 7200, 0); err == nil {
		t.Error("two hours in 1 MB was accepted")
	}
}

func TestEncode(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("needs ffmpeg")
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "in put.mkv")
	out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=s=640x360:r=60:d=3,noise=alls=20:allf=t",
		"-f", "lavfi", "-i", "sine=d=3",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", in).CombinedOutput()
	if err != nil {
		t.Skipf("can't make a test video: %s", out)
	}
	for _, args := range [][]string{
		{"-size", "300k"},
		{"-size", "300k", "-quality", "fast"},
		{"-size", "200k", "-mute", "-from", "1"},
		{"-size", "500"}, // fits already: repackaged
	} {
		result := filepath.Join(dir, "out.mp4")
		args = append(args, "-y", "-quiet", "-o", result, in)
		if code := run(context.Background(), args); code != 0 {
			t.Errorf("%q: exit code %d", args, code)
			continue
		}
		o, _, _ := parseArgs(args)
		m, err := probe(context.Background(), result)
		if err != nil || m.size > o.limit || m.duration < 1.9 {
			t.Errorf("%q: %+v, %v", args, m, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".partial*")); len(left) > 0 {
		t.Errorf("left behind %q", left)
	}
	if _, err := os.Stat(in); err != nil {
		t.Error("input is gone")
	}
}
