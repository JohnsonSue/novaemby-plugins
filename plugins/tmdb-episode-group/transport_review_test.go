package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Opt-in: compare identical batches against a loopback TLS server with a
// short response delay. All clients trust only the test server certificate.
func TestConnectionSimulation(t *testing.T) {
	if *simSize == 0 {
		t.Skip("set -sim-size=800")
	}
	for _, h2 := range []bool{false, true} {
		var conns atomic.Int64
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(2 * time.Millisecond)
			fmt.Fprint(w, "ok")
		}))
		srv.EnableHTTP2 = h2
		srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				conns.Add(1)
			}
		}
		srv.StartTLS()
		for _, width := range []int{4, 8} {
			for _, wide := range []bool{false, true} {
				tr := http.DefaultTransport.(*http.Transport).Clone()
				if wide {
					tr = newPluginTransport()
				}
				tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				client := httpClient(5 * time.Second)
				client.Transport = tr
				var total atomic.Int64
				get := func() {
					start := time.Now()
					res, err := client.Get(srv.URL)
					if err != nil {
						t.Error(err)
						return
					}
					b, err := io.ReadAll(res.Body)
					res.Body.Close()
					if err != nil || string(b) != "ok" || (res.ProtoMajor == 2) != h2 {
						t.Error(err, res.Proto)
					}
					total.Add(time.Since(start).Nanoseconds())
				}
				get() // establish protocol and one connection, excluded below
				conns.Store(0)
				total.Store(0)
				start, cpu := time.Now(), processCPU()
				const n = 480
				for i := 0; i < n; i += width {
					var wg sync.WaitGroup
					wg.Add(width)
					for range width {
						go func() { defer wg.Done(); get() }()
					}
					wg.Wait()
				}
				t.Logf("h2=%t width=%d pool=%t N=%d new=%d mean=%.3fms wall=%.2fms CPU=%.2fms", h2, width, wide, n, conns.Load(), float64(total.Load())/n/1e6, float64(time.Since(start))/1e6, float64(processCPU()-cpu)/1e6)
				tr.CloseIdleConnections()
			}
		}
		srv.Close()
	}
}

// The cache takes ownership of response bytes. Include the mandatory copy
// when returning scratch to the pool, and test both known and unknown sizes.
func BenchmarkTMDBBody(b *testing.B) {
	for _, n := range []int{80, 2048, 65536} {
		data := bytes.Repeat([]byte("x"), n)
		for _, known := range []bool{false, true} {
			for _, pooled := range []bool{false, true} {
				b.Run(fmt.Sprintf("bytes%d/known%t/pool%t", n, known, pooled), func(b *testing.B) {
					pool := sync.Pool{New: func() any { return new(bytes.Buffer) }}
					var hold [16][]byte
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						var buf *bytes.Buffer
						if pooled {
							buf = pool.Get().(*bytes.Buffer)
							buf.Reset()
						} else {
							buf = new(bytes.Buffer)
						}
						if known {
							buf.Grow(n + bytes.MinRead)
						}
						if _, err := buf.ReadFrom(io.LimitReader(bytes.NewReader(data), tmdbBodyLimit+1)); err != nil {
							b.Fatal(err)
						}
						body := buf.Bytes()
						if pooled {
							body = bytes.Clone(body)
							if buf.Cap() <= 1<<20 {
								pool.Put(buf)
							}
						}
						hold[i%len(hold)] = body
					}
					if len(hold[0]) != n {
						b.Fatal("bad length")
					}
				})
			}
		}
	}
}

func TestScanResponseOwnership(t *testing.T) {
	stats := new(scanCounters)
	read := func(c byte, n int, declared int64) []byte {
		t.Helper()
		r := &http.Response{Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{c}, n))), ContentLength: declared}
		got, err := readTMDBBody(r, stats)
		if err != nil || len(got) != n || got[0] != c {
			t.Fatal("response", n, err)
		}
		return got
	}
	first := read('a', 2048, -1)
	for range 20 {
		read('b', 2048, 2048)
	}
	read('c', 65536, 65536)
	read('d', 1<<20, -1)
	if !bytes.Equal(first, bytes.Repeat([]byte{'a'}, 2048)) {
		t.Fatal("pooled data changed cached response")
	}
	if b, _ := stats.responseBuffers.Get().(*bytes.Buffer); b != nil && (b.Len() != 0 || b.Cap() > 128<<10) {
		t.Fatal("oversized scratch")
	}
}
func TestTransportPolicy(t *testing.T) {
	tm := newTMDB(Config{})
	host := newHostClient("http://host.invalid", "")
	tr := tm.hc.Transport.(*http.Transport)
	if host.hc.Transport != tr || tr.MaxIdleConnsPerHost != 8 || tr.MaxIdleConns != 32 || tr.IdleConnTimeout != 30*time.Second || tr.DisableCompression || !tr.ForceAttemptHTTP2 || tr.DisableKeepAlives {
		t.Fatal("transport policy")
	}
	if tm.hc.Timeout != 20*time.Second || host.hc.Timeout != 25*time.Second || tm.hc.CheckRedirect(nil, nil) != http.ErrUseLastResponse || host.hc.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("timeout or redirect policy")
	}
}
