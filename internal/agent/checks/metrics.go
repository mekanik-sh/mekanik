package checks

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MetricRule marks a condition unhealthy when any sample of a metric exceeds Max.
type MetricRule struct {
	Metric    string  `json:"metric"`
	Condition string  `json:"condition"`
	Max       float64 `json:"max"`
	// DeviceLabel is the label carrying the device UUID; default "UUID", as dcgm-exporter uses.
	DeviceLabel string `json:"deviceLabel,omitempty"`
}

// Metrics scrapes a Prometheus endpoint such as dcgm-exporter and applies
// threshold rules to it. A rule whose metric is absent fails the check.
type Metrics struct {
	CheckName string
	URL       string
	Rules     []MetricRule
	Client    *http.Client
}

func (m *Metrics) Name() string { return m.CheckName }

func (m *Metrics) Conditions() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range m.Rules {
		if !seen[r.Condition] {
			seen[r.Condition] = true
			out = append(out, r.Condition)
		}
	}
	return out
}

type sample struct {
	labels map[string]string
	value  float64
}

func (m *Metrics) Run(ctx context.Context) ([]Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.URL, nil)
	if err != nil {
		return nil, err
	}
	httpClient := m.Client
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("scraping %s: HTTP %d", m.URL, resp.StatusCode)
	}

	wanted := map[string]bool{}
	for _, r := range m.Rules {
		wanted[r.Metric] = true
	}
	samples := map[string][]sample{}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		name, s, ok := parseSample(sc.Text())
		if ok && wanted[name] {
			samples[name] = append(samples[name], s)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	byCondition := map[string]*Result{}
	for _, c := range m.Conditions() {
		r := healthy(c, "")
		byCondition[c] = &r
	}
	for _, rule := range m.Rules {
		got, ok := samples[rule.Metric]
		if !ok {
			return nil, fmt.Errorf("metric %s not found at %s", rule.Metric, m.URL)
		}
		label := rule.DeviceLabel
		if label == "" {
			label = "UUID"
		}
		res := byCondition[rule.Condition]
		for _, s := range got {
			if s.value > rule.Max {
				res.Healthy, res.Reason = false, "MetricOverThreshold"
				res.Message = fmt.Sprintf("%s is %g (max %g)", rule.Metric, s.value, rule.Max)
				if id := s.labels[label]; id != "" {
					res.FaultyDevices = append(res.FaultyDevices, id)
				}
			}
		}
	}
	var out []Result
	for _, c := range m.Conditions() {
		out = append(out, *byCondition[c])
	}
	return out, nil
}

// parseSample reads one line of the Prometheus text format.
func parseSample(line string) (string, sample, bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] == '#' {
		return "", sample{}, false
	}
	s := sample{labels: map[string]string{}}
	name, rest := line, ""
	if i := strings.IndexByte(line, '{'); i >= 0 {
		name = line[:i]
		rest = line[i+1:]
		for {
			rest = strings.TrimLeft(rest, ", ")
			if strings.HasPrefix(rest, "}") {
				rest = rest[1:]
				break
			}
			eq := strings.Index(rest, `="`)
			if eq < 0 {
				return "", sample{}, false
			}
			key := rest[:eq]
			rest = rest[eq+2:]
			var val strings.Builder
			closed := false
			for j := 0; j < len(rest); j++ {
				if rest[j] == '\\' && j+1 < len(rest) {
					j++
					val.WriteByte(rest[j])
					continue
				}
				if rest[j] == '"' {
					rest = rest[j+1:]
					closed = true
					break
				}
				val.WriteByte(rest[j])
			}
			if !closed {
				return "", sample{}, false
			}
			s.labels[key] = val.String()
		}
	} else if i := strings.IndexAny(line, " \t"); i >= 0 {
		name, rest = line[:i], line[i:]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", sample{}, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", sample{}, false
	}
	s.value = v
	return name, s, true
}
