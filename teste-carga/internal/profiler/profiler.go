// Pacote profiler coleta métricas do servidor pelo net/http/pprof durante o
// teste: amostras periódicas de goroutines e heap (formato texto debug=1) e
// os perfis binários de CPU e heap para análise com `go tool pprof`.
//
// O pprof do servidor só existe com DEV_MODE=true e PPROF_ADDRESS definido;
// sem ele o teste segue e o relatório marca "pprof indisponível".
package profiler

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Sample é uma leitura do estado do servidor; Elapsed é o tempo desde o início.
type Sample struct {
	Elapsed        time.Duration `json:"at_ns"`
	Goroutines     int           `json:"goroutines"`
	HeapAllocBytes uint64        `json:"heap_alloc_bytes"`
	HeapInuseBytes uint64        `json:"heap_inuse_bytes"`
}

// Sampler lê o pprof exposto em BaseURL (ex.: http://localhost:6060).
type Sampler struct {
	BaseURL  string
	Interval time.Duration
	HTTP     *http.Client
}

func (sampler *Sampler) get(requestContext context.Context, path string) (io.ReadCloser, error) {
	httpRequest, failure := http.NewRequestWithContext(requestContext, http.MethodGet, strings.TrimRight(sampler.BaseURL, "/")+path, nil)
	if failure != nil {
		return nil, failure
	}
	client := sampler.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	response, failure := client.Do(httpRequest)
	if failure != nil {
		return nil, failure
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("pprof %s respondeu %d", path, response.StatusCode)
	}
	return response.Body, nil
}

// Available diz se o índice do pprof responde.
func (sampler *Sampler) Available(requestContext context.Context) bool {
	requestContext, cancel := context.WithTimeout(requestContext, 2*time.Second)
	defer cancel()
	body, failure := sampler.get(requestContext, "/debug/pprof/")
	if failure != nil {
		return false
	}
	body.Close()
	return true
}

// Run amostra na hora e depois a cada Interval até requestContext acabar. Leituras que
// falham são puladas.
func (sampler *Sampler) Run(requestContext context.Context, start time.Time) []Sample {
	var samples []Sample
	ticker := time.NewTicker(sampler.Interval)
	defer ticker.Stop()
	for {
		if sample, failure := sampler.sample(requestContext, start); failure == nil {
			samples = append(samples, sample)
		}
		select {
		case <-requestContext.Done():
			return samples
		case <-ticker.C:
		}
	}
}

func (sampler *Sampler) sample(requestContext context.Context, start time.Time) (Sample, error) {
	elapsed := time.Since(start)
	body, failure := sampler.get(requestContext, "/debug/pprof/goroutine?debug=1")
	if failure != nil {
		return Sample{}, failure
	}
	goroutines, failure := parseGoroutines(body)
	body.Close()
	if failure != nil {
		return Sample{}, failure
	}
	body, failure = sampler.get(requestContext, "/debug/pprof/heap?debug=1")
	if failure != nil {
		return Sample{}, failure
	}
	defer body.Close()
	alloc, inuse, failure := parseHeap(body)
	if failure != nil {
		return Sample{}, failure
	}
	return Sample{Elapsed: elapsed, Goroutines: goroutines, HeapAllocBytes: alloc, HeapInuseBytes: inuse}, nil
}

// CaptureCPU grava um perfil de CPU de seconds segundos em path.
func (sampler *Sampler) CaptureCPU(requestContext context.Context, seconds int, path string) error {
	return sampler.save(requestContext, fmt.Sprintf("/debug/pprof/profile?seconds=%d", seconds), path)
}

// CaptureHeap grava o perfil de heap atual em path.
func (sampler *Sampler) CaptureHeap(requestContext context.Context, path string) error {
	return sampler.save(requestContext, "/debug/pprof/heap", path)
}

func (sampler *Sampler) save(requestContext context.Context, url, path string) error {
	body, failure := sampler.get(requestContext, url)
	if failure != nil {
		return failure
	}
	defer body.Close()
	file, failure := os.Create(path)
	if failure != nil {
		return failure
	}
	if _, failure := io.Copy(file, body); failure != nil {
		file.Close()
		return failure
	}
	return file.Close()
}

// parseGoroutines lê "goroutine profile: total N" da primeira linha.
func parseGoroutines(reader io.Reader) (int, error) {
	line, failure := bufio.NewReader(reader).ReadString('\n')
	if failure != nil && line == "" {
		return 0, failure
	}
	const prefix = "goroutine profile: total "
	if !strings.HasPrefix(line, prefix) {
		return 0, errors.New("linha de total de goroutines não encontrada")
	}
	return strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, prefix)))
}

// parseHeap lê as linhas "# HeapAlloc = N" e "# HeapInuse = N".
func parseHeap(reader io.Reader) (alloc, inuse uint64, failure error) {
	var gotAlloc, gotInuse bool
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if value, found := strings.CutPrefix(line, "# HeapAlloc = "); found {
			if alloc, failure = strconv.ParseUint(strings.TrimSpace(value), 10, 64); failure != nil {
				return 0, 0, failure
			}
			gotAlloc = true
		} else if value, found := strings.CutPrefix(line, "# HeapInuse = "); found {
			if inuse, failure = strconv.ParseUint(strings.TrimSpace(value), 10, 64); failure != nil {
				return 0, 0, failure
			}
			gotInuse = true
		}
	}
	if failure := scanner.Err(); failure != nil {
		return 0, 0, failure
	}
	if !gotAlloc || !gotInuse {
		return 0, 0, errors.New("HeapAlloc/HeapInuse não encontrados")
	}
	return alloc, inuse, nil
}
