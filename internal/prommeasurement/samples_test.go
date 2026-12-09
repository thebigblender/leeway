package prommeasurement

import (
	"testing"
	"time"

	"github.com/prometheus/common/model"
)

func TestCounterDeltasUseCompleteRawSamples(t *testing.T) {
	start := model.Time(10000)
	up := []model.SamplePair{
		{Timestamp: start.Add(time.Second), Value: 1},
		{Timestamp: start.Add(3 * time.Second), Value: 1},
		{Timestamp: start.Add(5 * time.Second), Value: 1},
	}
	counter := []model.SamplePair{
		{Timestamp: up[0].Timestamp, Value: 15},
		{Timestamp: up[1].Timestamp, Value: 17},
		{Timestamp: up[2].Timestamp, Value: 20},
	}
	end := start.Time().Add(6 * time.Second)
	if !covered(up, start.Time(), end) {
		t.Fatal("expected complete scrape coverage")
	}
	if count, ok := delta(up, counter); !ok || count != 5 {
		t.Fatalf("delta = %d (%v), want exactly 5", count, ok)
	}
	if covered([]model.SamplePair{up[0], up[2]}, start.Time(), end) {
		t.Fatal("missing interior scrape counted as coverage")
	}
	if covered(up, up[0].Timestamp.Time(), end) {
		t.Fatal("pre-window counter baseline counted as coverage")
	}
	if _, ok := delta(up, counter[1:]); ok {
		t.Fatal("missing baseline counter was treated as zero")
	}
	counter[1].Value = 2
	if _, ok := delta(up, counter); ok {
		t.Fatal("counter reset was accepted")
	}
}
