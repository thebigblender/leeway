package dockerruntime

import (
	"strings"
	"testing"
)

func TestParseInFlight(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sample  string
		want    int
		wantErr bool
	}{
		{name: "active", sample: "demo_in_flight_requests 2\n", want: 2},
		{name: "idle", sample: "demo_in_flight_requests 0\n"},
		{name: "missing", sample: "go_goroutines 0\n", wantErr: true},
		{name: "invalid", sample: "demo_in_flight_requests NaN\n", wantErr: true},
		{name: "negative", sample: "demo_in_flight_requests -1\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count, err := parseInFlight(strings.NewReader(tc.sample))
			if count != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("parseInFlight returned (%d, %v), want count %d and error %v", count, err, tc.want, tc.wantErr)
			}
		})
	}
}
