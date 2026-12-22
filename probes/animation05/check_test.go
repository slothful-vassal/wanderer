package main

import (
	"encoding/binary"
	"image"
	"testing"
)

func TestFrozenCorpus(t *testing.T) {
	if _, _, err := loadCorpus("corpus"); err != nil {
		t.Fatal(err)
	}
}

func TestFullFrame(t *testing.T) {
	// A miniature data protocol only; never passed to a codec or Worker.
	f := fixture{Format: "png", Bytes: 3, Width: 1, Height: 2, OutputWidth: 1, OutputHeight: 2}
	const h = `{"worker_init_ms":1,"input_bytes":3,"input_width":1,"input_height":2,"outputs":[{"name":"full.png","format":"png","width":1,"height":2,"bytes":3,"ms":2}]}`
	packet := binary.BigEndian.AppendUint32(nil, uint32(len(h)))
	packet = append(packet, h...)
	packet = append(packet, "xyz"...)
	if body, err := checkFrame(packet, f); err != nil || string(body) != "xyz" {
		t.Fatal("complete full-only data frame did not pass", err)
	}
}

func TestClockwise(t *testing.T) {
	for p, q := range map[image.Point]image.Point{
		image.Pt(0, 0):     image.Pt(115, 0),
		image.Pt(179, 115): image.Pt(0, 179),
		image.Pt(12, 33):   image.Pt(82, 12),
	} {
		if got := clockwise(p, 116); got != q {
			t.Errorf("clockwise(%v) = %v, want %v", p, got, q)
		}
	}
}
