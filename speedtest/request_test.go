package speedtest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPPingRejectsHTTPErrorAfterRedirect(t *testing.T) {
	targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer targetServer.Close()

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetServer.URL, http.StatusTemporaryRedirect)
	}))
	defer redirectServer.Close()

	client := New()
	target := &Server{URL: redirectServer.URL + "/speedtest/upload.php", Context: client}
	latencies, err := target.HTTPPing(context.Background(), 1, 0, nil)
	if !errors.Is(err, ErrConnectTimeout) {
		t.Fatalf("HTTPPing error is %v, want %v", err, ErrConnectTimeout)
	}
	if len(latencies) != 0 {
		t.Fatalf("HTTPPing returned %d latencies for HTTP 500, want 0", len(latencies))
	}
}

func TestHTTPPingAcceptsSuccessfulResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := New()
	target := &Server{URL: server.URL + "/speedtest/upload.php", Context: client}
	latencies, err := target.HTTPPing(context.Background(), 1, 0, nil)
	if err != nil {
		t.Fatalf("HTTPPing failed: %v", err)
	}
	if len(latencies) != 1 {
		t.Fatalf("HTTPPing returned %d latencies, want 1", len(latencies))
	}
}

func TestDownloadRejectsHTTPErrorWithoutCountingBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("error response body"))
	}))
	defer server.Close()

	client := New()
	client.SetNThread(1)
	client.SetRateCaptureFrequency(time.Millisecond)
	client.SetCaptureTime(10 * time.Millisecond)
	target := &Server{URL: server.URL + "/speedtest/upload.php", Context: client}
	if err := target.DownloadTestContext(context.Background()); err != nil {
		t.Fatalf("DownloadTestContext failed: %v", err)
	}
	if target.DLSpeed != -1 {
		t.Fatalf("download speed is %v for HTTP 500, want -1", target.DLSpeed)
	}
	if downloaded := client.GetTotalDownload(); downloaded != 0 {
		t.Fatalf("counted %d bytes from HTTP 500 response, want 0", downloaded)
	}
}

func TestDownloadTestsResolveTemporaryRedirect(t *testing.T) {
	for _, mode := range []string{"single", "multi"} {
		t.Run(mode, func(t *testing.T) {
			client := New()
			client.SetNThread(2)
			client.SetRateCaptureFrequency(10 * time.Millisecond)
			client.SetCaptureTime(200 * time.Millisecond)

			servers := Servers{}
			count := 1
			if mode == "multi" {
				count = 2
			}
			for i := 0; i < count; i++ {
				var redirects, downloads atomic.Int64
				final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.RequestURI() != "/cdn/download.jpg?token=keep%2Bme" {
						t.Errorf("final URL = %q, want redirected path and query", r.URL.RequestURI())
					}
					if r.Method == http.MethodGet {
						downloads.Add(1)
					}
					_, _ = w.Write([]byte("download"))
				}))
				t.Cleanup(final.Close)
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.RequestURI() != "/speedtest/random1000x1000.jpg?source=listed" {
						t.Errorf("origin URL = %q, want download image with listed query", r.URL.RequestURI())
						w.WriteHeader(http.StatusNotFound)
						return
					}
					redirects.Add(1)
					http.Redirect(w, r, final.URL+"/cdn/download.jpg?token=keep%2Bme", http.StatusTemporaryRedirect)
				}))
				t.Cleanup(origin.Close)
				listedURL := origin.URL + "/speedtest/upload.php?source=listed"
				server := &Server{ID: origin.URL, URL: listedURL, Context: client}
				servers = append(servers, server)
				defer func() {
					if got := redirects.Load(); got != 1 {
						t.Errorf("server %q saw %d redirects, want 1", server.ID, got)
					}
					if got := downloads.Load(); got < 2 {
						t.Errorf("server %q saw %d measured requests, want at least 2", server.ID, got)
					}
					if server.URL != listedURL {
						t.Errorf("server URL changed to %q, want %q", server.URL, listedURL)
					}
				}()
			}

			var err error
			if mode == "multi" {
				err = servers[0].MultiDownloadTestContext(context.Background(), servers)
			} else {
				err = servers[0].DownloadTest()
			}
			if err != nil {
				t.Fatalf("download test failed: %v", err)
			}
			if got := client.GetTotalDownload(); got <= 0 {
				t.Errorf("counted %d downloaded bytes, want a positive value", got)
			}
		})
	}
}

func TestDownloadTestContextUsesListedURLWhenProbeDoesNotResolve(t *testing.T) {
	for _, probeStatus := range []int{http.StatusOK, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(probeStatus), func(t *testing.T) {
			var probes, downloads atomic.Int64
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/unavailable.jpg":
					if r.Method != http.MethodHead {
						t.Errorf("received measured request at rejected probe URL")
					}
					w.WriteHeader(probeStatus)
					return
				case "/speedtest/random1000x1000.jpg":
				default:
					t.Errorf("origin path = %q, want download image", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.Method == http.MethodHead {
					probes.Add(1)
					if probeStatus == http.StatusOK {
						w.WriteHeader(probeStatus)
					} else {
						http.Redirect(w, r, "/unavailable.jpg", http.StatusTemporaryRedirect)
					}
					return
				}
				downloads.Add(1)
				_, _ = w.Write([]byte("download"))
			}))
			defer origin.Close()

			client := New(WithDoer(origin.Client()))
			client.SetNThread(1)
			client.SetRateCaptureFrequency(10 * time.Millisecond)
			client.SetCaptureTime(100 * time.Millisecond)
			server := &Server{URL: origin.URL + "/speedtest/upload.php", Context: client}
			if err := server.DownloadTestContext(context.Background()); err != nil {
				t.Fatalf("DownloadTestContext failed: %v", err)
			}
			if got := probes.Load(); got != 1 {
				t.Errorf("origin saw %d probes, want 1", got)
			}
			if got := downloads.Load(); got < 2 {
				t.Errorf("origin saw %d measured requests, want at least 2", got)
			}
		})
	}
}

func TestDownloadTestContextCancelsProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var probes atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("received measured request after canceling the probe")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		probes.Add(1)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
			t.Error("canceling the caller context did not cancel the probe")
		}
	}))
	defer origin.Close()

	client := New()
	client.SetNThread(1)
	client.SetRateCaptureFrequency(time.Millisecond)
	client.SetCaptureTime(10 * time.Millisecond)
	server := &Server{URL: origin.URL + "/speedtest/upload.php", Context: client}
	if err := server.DownloadTestContext(ctx); err != nil {
		t.Fatalf("DownloadTestContext failed: %v", err)
	}
	if got := probes.Load(); got != 1 {
		t.Errorf("origin saw %d probes, want 1", got)
	}
}

func TestMultiDownloadTestContextSharesProbeTimeout(t *testing.T) {
	var probes, primaryGets, auxiliaryGets atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			probes.Add(1)
			<-r.Context().Done()
			return
		}
		switch r.URL.Path {
		case "/primary/random1000x1000.jpg":
			primaryGets.Add(1)
		case "/auxiliary/random1000x1000.jpg":
			auxiliaryGets.Add(1)
		default:
			t.Errorf("unexpected download path %q", r.URL.Path)
		}
		_, _ = w.Write([]byte("download"))
	}))
	defer origin.Close()

	client := New()
	client.SetNThread(2)
	client.SetRateCaptureFrequency(10 * time.Millisecond)
	client.SetCaptureTime(100 * time.Millisecond)
	primary := &Server{ID: "primary", URL: origin.URL + "/primary/upload.php", Context: client}
	auxiliary := &Server{ID: "auxiliary", URL: origin.URL + "/auxiliary/upload.php", Context: client}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := primary.MultiDownloadTestContext(ctx, Servers{primary, auxiliary}); err != nil {
		t.Fatalf("MultiDownloadTestContext failed: %v", err)
	}
	if got := probes.Load(); got != 1 {
		t.Errorf("origin saw %d stalled probes, want 1 across both servers", got)
	}
	if primaryGets.Load() == 0 || auxiliaryGets.Load() == 0 {
		t.Errorf("primary and auxiliary measured requests = %d and %d, want both positive", primaryGets.Load(), auxiliaryGets.Load())
	}
}

func TestDownloadTestContext(t *testing.T) {
	idealSpeed := 0.1 * 8 * float64(runtime.NumCPU()) * 10 / 0.1 // one mockRequest per second with all CPU cores
	delta := 0.15
	latency, _ := time.ParseDuration("5ms")
	server := Server{
		URL:     "https://dummy.com/upload.php",
		Latency: latency,
		Context: defaultClient,
	}

	server.Context.Reset()
	server.Context.SetRateCaptureFrequency(time.Millisecond)
	server.Context.SetCaptureTime(time.Second)

	err := server.downloadTestContext(
		context.Background(),
		func(ctx context.Context) error {
			return mockRequest(ctx, &server, 3)
		},
	)
	if err != nil {
		t.Error(err)
	}
	value := server.Context.GetAvgDownloadRate()
	if value < idealSpeed*(1-delta) || idealSpeed*(1+delta) < value {
		t.Errorf("got unexpected server.DLSpeed '%v', expected between %v and %v", value, idealSpeed*(1-delta), idealSpeed*(1+delta))
	}
	if server.TestDuration.Download == nil || *server.TestDuration.Download != *server.TestDuration.Total {
		t.Errorf("can't count test duration, server.TestDuration.Download=%v, server.TestDuration.Total=%v", server.TestDuration.Download, server.TestDuration.Total)
	}
}

func TestUploadTestContext(t *testing.T) {
	idealSpeed := 0.1 * 8 * 1 * 10 / 0.1 // upload test is explicitly single-threaded below
	delta := 0.15                        // tolerance scope (-0.05, +0.05)

	latency, _ := time.ParseDuration("5ms")
	server := Server{
		URL:     "https://dummy.com/upload.php",
		Latency: latency,
		Context: defaultClient,
	}

	server.Context.Reset()
	server.Context.SetRateCaptureFrequency(time.Millisecond)
	server.Context.SetCaptureTime(time.Second)
	server.Context.SetNThread(1)

	err := server.uploadTestContext(
		context.Background(),
		mockRequest,
	)
	if err != nil {
		t.Error(err)
	}
	value := server.Context.GetAvgUploadRate()
	if value < idealSpeed*(1-delta) || idealSpeed*(1+delta) < value {
		t.Errorf("got unexpected server.ULSpeed '%v', expected between %v and %v", value, idealSpeed*(1-delta), idealSpeed*(1+delta))
	}
	if server.TestDuration.Upload == nil || *server.TestDuration.Upload != *server.TestDuration.Total {
		t.Errorf("can't count test duration, server.TestDuration.Upload=%v, server.TestDuration.Total=%v", server.TestDuration.Upload, server.TestDuration.Total)
	}
}

func mockRequest(ctx context.Context, s *Server, w int) error {
	dc := s.Context.NewChunk()
	// (0.1MegaByte * 8bit * nConn * 10loop) / 0.1s = n*80Megabit
	// sleep has bad deviation on windows
	// ref https://github.com/golang/go/issues/44343
	dc.GetParent().AddTotalDownload(1 * 1000 * 1000)
	dc.GetParent().AddTotalUpload(1 * 1000 * 1000)
	time.Sleep(time.Millisecond * 100)
	return nil
}

func TestPautaFilter(t *testing.T) {
	//vector := []float64{6, 6, 6, 6, 6, 6, 6, 6, 6, 6}
	vector0 := []int64{26, 23, 32}
	vector1 := []int64{3, 4, 5, 6, 6, 6, 1, 7, 9, 5, 200}
	_, _, std, _, _ := StandardDeviation(vector0)
	if std != 3 {
		t.Fail()
	}

	result := pautaFilter(vector1)
	if len(result) != 10 {
		t.Fail()
	}
}
