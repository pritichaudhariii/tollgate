package metrics

import (
	"strings"
	"testing"
)

func TestExposition(t *testing.T) {
	r := &Registry{}
	requests := r.Counter("requests_total", "Requests.", "team", "status")
	open := r.Gauge("breaker_open", "Open circuits.", "provider")
	seconds := r.Histogram("seconds", "Latency.", []float64{0.1, 1})

	requests.Add(2, "search", "200")
	requests.Add(1, "ads", "429")
	requests.Add(1, `we"ird`, "200")
	open.Set(1, "primary")
	open.Set(0, "primary")
	for _, v := range []float64{0.05, 0.1, 0.5, 3} {
		seconds.Observe(v)
	}

	var b strings.Builder
	if _, err := r.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	want := `# HELP requests_total Requests.
# TYPE requests_total counter
requests_total{team="ads",status="429"} 1
requests_total{team="search",status="200"} 2
requests_total{team="we\"ird",status="200"} 1
# HELP breaker_open Open circuits.
# TYPE breaker_open gauge
breaker_open{provider="primary"} 0
# HELP seconds Latency.
# TYPE seconds histogram
seconds_bucket{le="0.1"} 2
seconds_bucket{le="1"} 3
seconds_bucket{le="+Inf"} 4
seconds_sum 3.65
seconds_count 4
`
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}
	if requests.Value("search", "200") != 2 {
		t.Fatal("Value")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("the wrong number of label values is a programming error")
		}
	}()
	requests.Add(1, "only-one")
}
