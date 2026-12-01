package profiler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(test *testing.T, name string) []byte {
	test.Helper()
	data, failure := os.ReadFile(filepath.Join("testdata", name))
	if failure != nil {
		test.Fatal(failure)
	}
	return data
}

func TestParseGoroutines(test *testing.T) {
	count, failure := parseGoroutines(strings.NewReader(string(fixture(test, "goroutine.txt"))))
	if failure != nil || count != 14 {
		test.Fatalf("parseGoroutines = %d, %v; esperado 14", count, failure)
	}
	if _, failure := parseGoroutines(strings.NewReader("outra coisa\n")); failure == nil {
		test.Fatal("esperava erro sem a linha de total")
	}
}

func TestParseHeap(test *testing.T) {
	alloc, inuse, failure := parseHeap(strings.NewReader(string(fixture(test, "heap.txt"))))
	if failure != nil || alloc != 1524488 || inuse != 2842624 {
		test.Fatalf("parseHeap = %d, %d, %v", alloc, inuse, failure)
	}
	if _, _, failure := parseHeap(strings.NewReader("# HeapAlloc = 10\n")); failure == nil {
		test.Fatal("esperava erro sem HeapInuse")
	}
}

// fakePprof serve as fixtures nos caminhos do net/http/pprof.
func fakePprof(test *testing.T) *httptest.Server {
	test.Helper()
	goroutines, heapProfile := fixture(test, "goroutine.txt"), fixture(test, "heap.txt")
	router := http.NewServeMux()
	router.HandleFunc("/debug/pprof/", func(writer http.ResponseWriter, httpRequest *http.Request) { _, _ = writer.Write([]byte("index")) })
	router.HandleFunc("/debug/pprof/goroutine", func(writer http.ResponseWriter, httpRequest *http.Request) { _, _ = writer.Write(goroutines) })
	router.HandleFunc("/debug/pprof/heap", func(writer http.ResponseWriter, httpRequest *http.Request) {
		if httpRequest.URL.Query().Get("debug") == "1" {
			_, _ = writer.Write(heapProfile)
			return
		}
		_, _ = writer.Write([]byte("heap-binario"))
	})
	router.HandleFunc("/debug/pprof/profile", func(writer http.ResponseWriter, httpRequest *http.Request) {
		_, _ = writer.Write([]byte("cpu-" + httpRequest.URL.Query().Get("seconds")))
	})
	server := httptest.NewServer(router)
	test.Cleanup(server.Close)
	return server
}

func TestSamplerRun(test *testing.T) {
	server := fakePprof(test)
	sampler := &Sampler{BaseURL: server.URL, Interval: 10 * time.Millisecond}
	if !sampler.Available(context.Background()) {
		test.Fatal("Available = false")
	}
	requestContext, cancel := context.WithTimeout(context.Background(), 55*time.Millisecond)
	defer cancel()
	samples := sampler.Run(requestContext, time.Now())
	if len(samples) < 3 {
		test.Fatalf("%d amostras, esperado >= 3", len(samples))
	}
	if samples[0].Goroutines != 14 || samples[0].HeapAllocBytes != 1524488 || samples[0].HeapInuseBytes != 2842624 {
		test.Fatalf("amostra inesperada: %+v", samples[0])
	}
}

func TestSamplerCapture(test *testing.T) {
	server := fakePprof(test)
	sampler := &Sampler{BaseURL: server.URL}
	directory := test.TempDir()
	cpuProfilePath, heapProfilePath := filepath.Join(directory, "cpu.pprof"), filepath.Join(directory, "heap.pprof")
	if failure := sampler.CaptureCPU(context.Background(), 3, cpuProfilePath); failure != nil {
		test.Fatalf("CaptureCPU: %v", failure)
	}
	if failure := sampler.CaptureHeap(context.Background(), heapProfilePath); failure != nil {
		test.Fatalf("CaptureHeap: %v", failure)
	}
	if got, _ := os.ReadFile(cpuProfilePath); string(got) != "cpu-3" {
		test.Fatalf("cpu.pprof = %q", got)
	}
	if got, _ := os.ReadFile(heapProfilePath); string(got) != "heap-binario" {
		test.Fatalf("heap.pprof = %q", got)
	}
}

func TestSamplerUnavailable(test *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	sampler := &Sampler{BaseURL: url, Interval: 5 * time.Millisecond}
	if sampler.Available(context.Background()) {
		test.Fatal("Available = true com servidor fechado")
	}
	requestContext, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if samples := sampler.Run(requestContext, time.Now()); len(samples) != 0 {
		test.Fatalf("amostras com servidor fechado: %d", len(samples))
	}
	if failure := sampler.CaptureHeap(context.Background(), filepath.Join(test.TempDir(), "h")); failure == nil {
		test.Fatal("CaptureHeap deveria falhar")
	}
}
