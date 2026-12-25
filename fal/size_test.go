package fal

import (
	"bytes"
	"image"
	"image/jpeg"
	"testing"
)

func TestParseAspect(t *testing.T) {
	for _, tc := range []struct {
		ratio string
		want  float64
	}{
		{"16:9", 16.0 / 9}, {"16x9", 16.0 / 9}, {"16×9", 16.0 / 9}, {"16/9", 16.0 / 9}, {"2,35:1", 2.35},
		{" 2.35 ", 2.35}, {"10:1", 4}, {"1:10", 0.25},
	} {
		if got, ok := ParseAspect(tc.ratio); !ok || got != tc.want {
			t.Errorf("ParseAspect(%q) = %v, %v; want %v", tc.ratio, got, ok, tc.want)
		}
	}
	for _, ratio := range []string{"", "wide", "16:", "0:9", "-1:2", "NaN", "Inf:1"} {
		if _, ok := ParseAspect(ratio); ok {
			t.Errorf("ParseAspect(%q) read a ratio", ratio)
		}
	}
}

func TestResolveSize(t *testing.T) {
	for _, tc := range []struct {
		name         string
		model        string
		aspect       string
		w, h         int
		wantW, wantH int
	}{
		{"square default", ModelFlux2Pro, "", 0, 0, 1024, 1024},
		{"16:9", ModelFlux2Pro, "16:9", 0, 0, 1024, 576},
		{"9:16", ModelFlux2Pro, "9:16", 0, 0, 576, 1024},
		{"3:2", ModelFlux2Pro, "3:2", 0, 0, 1024, 688},
		{"21:9", ModelFlux2Pro, "21:9", 0, 0, 1024, 432},
		// Past 4:1 the short side would fall under fal's floor.
		{"10:1 stops at 4:1", ModelFlux2Pro, "10:1", 0, 0, 1024, 256},
		{"a full size beats the ratio", ModelFlux2Pro, "16:9", 512, 512, 512, 512},
		{"width completes from the ratio", ModelFlux2Pro, "16:9", 800, 0, 800, 464},
		{"height completes from the ratio", ModelFlux2Pro, "16:9", 0, 600, 1072, 608},
		{"width alone is square", ModelFlux2Pro, "", 800, 0, 800, 800},
		{"sides go on the 16 px grid", ModelFlux2Pro, "", 1000, 700, 1008, 704},
		{"a side under fal's floor is raised", ModelFlux2Pro, "", 1024, 96, 1024, 256},
		{"a side over fal's cap scales the picture", ModelFlux2Pro, "", 3200, 1024, 2560, 832},
		{"a size at the cap stays under it on the grid", ModelFlux2Pro, "", 2500, 1600, 2496, 1600},
		{"gpt image unsized draws about 2 MP", ModelGPTImage2, "16:9", 0, 0, 1920, 1088},
		{"gpt image unsized square", ModelGPTImage2, "", 0, 0, 1440, 1440},
		{"gpt image keeps an explicit size", ModelGPTImage2, "", 1024, 1024, 1024, 1024},
		{"gpt image scales a size over 2 MP down", ModelGPTImage2, "", 2048, 1536, 1664, 1248},
		{"gpt image raises a size under its least area", ModelGPTImage2, "", 1024, 576, 1088, 608},
		{"gpt image stops at 3:1", ModelGPTImage2, "4:1", 0, 0, 2560, 864},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var aspect float64
			if tc.aspect != "" {
				var ok bool
				if aspect, ok = ParseAspect(tc.aspect); !ok {
					t.Fatalf("ParseAspect(%q) failed", tc.aspect)
				}
			}
			w, h, err := resolveSize(tc.model, aspect, tc.w, tc.h)
			if err != nil {
				t.Fatal(err)
			}
			if w != tc.wantW || h != tc.wantH {
				t.Fatalf("got %dx%d, want %dx%d", w, h, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestDimensions(t *testing.T) {
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 40, 30)), nil); err != nil {
		t.Fatal(err)
	}
	riff := func(chunk string, payload ...byte) []byte {
		b := append([]byte("RIFF\x00\x00\x00\x00WEBP"+chunk+"\x00\x00\x00\x00"), payload...)
		return append(b, make([]byte, 16)...)
	}
	for _, tc := range []struct {
		name         string
		img          []byte
		wantW, wantH int
	}{
		{"png", pngBytes(t, 320, 180), 320, 180},
		{"jpeg", jpg.Bytes(), 40, 30},
		// VP8X: flags and reserved, then width-1 and height-1 in 24 bits each.
		{"webp extended", riff("VP8X", 0, 0, 0, 0, 0xff, 0x01, 0, 0x2b, 0x01, 0), 512, 300},
		// VP8: frame tag, start code, then 14-bit width and height.
		{"webp lossy", riff("VP8 ", 0, 0, 0, 0x9d, 0x01, 0x2a, 0x00, 0x02, 0x2c, 0x01), 512, 300},
		// VP8L: signature, then width-1 and height-1 in 14 bits each.
		{"webp lossless", riff("VP8L", 0x2f, 0xff, 0xc1, 0x4a, 0x00), 512, 300},
		{"no image", []byte("plain text, long enough to pass any length check"), 0, 0},
	} {
		if w, h := dimensions(tc.img); w != tc.wantW || h != tc.wantH {
			t.Errorf("%s: %dx%d, want %dx%d", tc.name, w, h, tc.wantW, tc.wantH)
		}
	}
}

func TestCost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		model  string
		w, h   int
		inputs [][2]int
		want   int64
		priced bool
	}{
		{"pro under one MP", ModelFlux2Pro, 1024, 576, nil, 30_000_000, true},
		{"pro 2.25 MP rounds up to 3", ModelFlux2Pro, 2048, 1152, nil, 60_000_000, true},
		{"pro edit adds the base's MP", ModelFlux2Pro, 1024, 576, [][2]int{{1920, 1080}}, 60_000_000, true},
		{"pro edit, base of unknown size", ModelFlux2Pro, 1024, 576, [][2]int{{0, 0}}, 45_000_000, true},
		{"gpt image 1080p", ModelGPTImage2, 1920, 1088, nil, 40_000_000, true},
		{"gpt image square", ModelGPTImage2, 1440, 1440, nil, 53_000_000, true},
		{"gpt image portrait", ModelGPTImage2, 1088, 1920, nil, 42_000_000, true},
		{"unknown model has no price", "fal-ai/some-other", 1024, 1024, nil, 0, false},
	} {
		if got, ok := Cost(tc.model, tc.w, tc.h, tc.inputs...); ok != tc.priced || got != tc.want {
			t.Errorf("%s: Cost = %d, %v; want %d, %v", tc.name, got, ok, tc.want, tc.priced)
		}
	}
}
