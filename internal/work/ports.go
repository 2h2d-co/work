package work

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
)

const (
	minTCPPort = 1
	maxTCPPort = 65535
)

// portSpec is a declared container port to publish on host loopback (127.0.0.1).
type portSpec struct {
	Name          string `json:"name,omitempty"`
	ContainerPort int    `json:"container_port"`
	HostPort      int    `json:"host_port,omitempty"`
}

// publishedPort describes a live container port published on host loopback.
type publishedPort struct {
	Name          string `json:"name,omitempty"`
	ContainerPort int    `json:"container_port"`
	HostIP        string `json:"host_ip"`
	HostPort      int    `json:"host_port"`
	URL           string `json:"url"`
}

func validatePortNumber(port int) error {
	if port < minTCPPort || port > maxTCPPort {
		return fmt.Errorf("port %d out of range (%d-%d)", port, minTCPPort, maxTCPPort)
	}
	return nil
}

func validatePortName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name {
		return fmt.Errorf("port name %q must not be empty or have surrounding whitespace", name)
	}
	for i, r := range trimmed {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		isSep := r == '-' || r == '_'
		if i == 0 && !isAlphaNum {
			return fmt.Errorf("port name %q must start with a letter or digit", name)
		}
		if !isAlphaNum && !isSep {
			return fmt.Errorf("invalid character %q in port name %q", r, name)
		}
	}
	return nil
}

// parsePortFlag parses a CLI or string port specification in "PORT" or "NAME:PORT" form.
func parsePortFlag(raw string) (portSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return portSpec{}, errors.New("port specification must not be empty")
	}

	var name string
	portPart := trimmed
	if idx := strings.IndexByte(trimmed, ':'); idx >= 0 {
		name = strings.TrimSpace(trimmed[:idx])
		portPart = strings.TrimSpace(trimmed[idx+1:])
		if strings.ContainsRune(portPart, ':') {
			return portSpec{}, fmt.Errorf("invalid port %q; expected PORT or NAME:PORT (host bindings are always ephemeral 127.0.0.1)", raw)
		}
		if err := validatePortName(name); err != nil {
			return portSpec{}, fmt.Errorf("invalid port %q: %w", raw, err)
		}
	}

	port, err := strconv.Atoi(portPart)
	if err != nil {
		return portSpec{}, fmt.Errorf("invalid port %q; expected PORT or NAME:PORT", raw)
	}
	if err := validatePortNumber(port); err != nil {
		return portSpec{}, fmt.Errorf("invalid port %q: %w", raw, err)
	}
	return portSpec{
		Name:          name,
		ContainerPort: port,
	}, nil
}

func parsePortFlags(raw []string) ([]portSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	specs := make([]portSpec, 0, len(raw))
	for _, entry := range raw {
		spec, err := parsePortFlag(entry)
		if err != nil {
			return nil, fmt.Errorf("--port: %w", err)
		}
		specs = append(specs, spec)
	}
	return mergePortSpecs(specs), nil
}

func parseConfigPortSpecs(field string, raw []any) ([]portSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	specs := make([]portSpec, 0, len(raw))
	for _, item := range raw {
		switch v := item.(type) {
		case int:
			if err := validatePortNumber(v); err != nil {
				return nil, fmt.Errorf("%s: %w", field, err)
			}
			specs = append(specs, portSpec{ContainerPort: v})
		case int64:
			port := int(v)
			if int64(port) != v {
				return nil, fmt.Errorf("%s: port %d out of range (%d-%d)", field, v, minTCPPort, maxTCPPort)
			}
			if err := validatePortNumber(port); err != nil {
				return nil, fmt.Errorf("%s: %w", field, err)
			}
			specs = append(specs, portSpec{ContainerPort: port})
		case string:
			spec, err := parsePortFlag(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", field, err)
			}
			specs = append(specs, spec)
		default:
			return nil, fmt.Errorf("%s: unsupported port entry %v (expected integer or \"NAME:PORT\" string)", field, item)
		}
	}
	return specs, nil
}

func mergePortSpecs(sources ...[]portSpec) []portSpec {
	var merged []portSpec
	indexByPort := make(map[int]int)
	for _, source := range sources {
		for _, spec := range source {
			if err := validatePortNumber(spec.ContainerPort); err != nil {
				continue
			}
			name := strings.TrimSpace(spec.Name)
			if idx, exists := indexByPort[spec.ContainerPort]; exists {
				if merged[idx].Name == "" && name != "" {
					merged[idx].Name = name
				}
				continue
			}
			indexByPort[spec.ContainerPort] = len(merged)
			merged = append(merged, portSpec{
				Name:          name,
				ContainerPort: spec.ContainerPort,
			})
		}
	}
	return merged
}

func formatLoopbackURL(hostIP string, hostPort int) string {
	ip := strings.TrimSpace(hostIP)
	if ip == "" {
		ip = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(ip, strconv.Itoa(hostPort))
}

func parseDockerPortOutput(raw string) []publishedPort {
	var result []publishedPort
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		left, right, ok := strings.Cut(trimmed, "->")
		if !ok {
			continue
		}
		portStr, _, _ := strings.Cut(strings.TrimSpace(left), "/")
		containerPort, err := strconv.Atoi(strings.TrimSpace(portStr))
		if err != nil || validatePortNumber(containerPort) != nil {
			continue
		}
		hostIP, hostPortStr, err := net.SplitHostPort(strings.TrimSpace(right))
		if err != nil {
			continue
		}
		hostPort, err := strconv.Atoi(hostPortStr)
		if err != nil || validatePortNumber(hostPort) != nil {
			continue
		}
		result = append(result, publishedPort{
			ContainerPort: containerPort,
			HostIP:        hostIP,
			HostPort:      hostPort,
			URL:           formatLoopbackURL(hostIP, hostPort),
		})
	}
	return result
}

func parseAppleInspectPorts(raw string) []publishedPort {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	type applePortEntry struct {
		HostAddress   string `json:"hostAddress"`
		HostPort      int    `json:"hostPort"`
		ContainerPort int    `json:"containerPort"`
	}
	type appleInspectEntry struct {
		Status        string `json:"status"`
		Configuration struct {
			PublishedPorts []applePortEntry `json:"publishedPorts"`
		} `json:"configuration"`
	}

	var entries []appleInspectEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		var single appleInspectEntry
		if singleErr := json.Unmarshal([]byte(trimmed), &single); singleErr != nil {
			return nil
		}
		entries = []appleInspectEntry{single}
	}
	if len(entries) == 0 {
		return nil
	}
	entry := entries[0]
	if entry.Status != "" && !strings.EqualFold(entry.Status, "running") {
		return nil
	}

	var ports []publishedPort
	for _, p := range entry.Configuration.PublishedPorts {
		if validatePortNumber(p.ContainerPort) != nil || validatePortNumber(p.HostPort) != nil {
			continue
		}
		hostIP := strings.TrimSpace(p.HostAddress)
		if hostIP == "" {
			hostIP = "127.0.0.1"
		}
		ports = append(ports, publishedPort{
			ContainerPort: p.ContainerPort,
			HostIP:        hostIP,
			HostPort:      p.HostPort,
			URL:           formatLoopbackURL(hostIP, p.HostPort),
		})
	}
	return ports
}

func allocateEphemeralLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate loopback host port: %w", err)
	}
	defer func() { _ = ln.Close() }()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port <= 0 {
		return 0, errors.New("allocate loopback host port: unexpected listener address")
	}
	return addr.Port, nil
}

func enrichPublishedPorts(live []publishedPort, specs []portSpec) []publishedPort {
	if len(live) == 0 {
		return nil
	}
	nameByPort := make(map[int]string, len(specs))
	orderByPort := make(map[int]int, len(specs))
	for i, spec := range specs {
		nameByPort[spec.ContainerPort] = spec.Name
		orderByPort[spec.ContainerPort] = i
	}

	out := make([]publishedPort, len(live))
	copy(out, live)
	for i := range out {
		if out[i].Name == "" {
			if name, ok := nameByPort[out[i].ContainerPort]; ok {
				out[i].Name = name
			}
		}
		if out[i].URL == "" && out[i].HostPort > 0 {
			out[i].URL = formatLoopbackURL(out[i].HostIP, out[i].HostPort)
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		oi, oki := orderByPort[out[i].ContainerPort]
		oj, okj := orderByPort[out[j].ContainerPort]
		if oki && okj && oi != oj {
			return oi < oj
		}
		if oki != okj {
			return oki
		}
		if out[i].ContainerPort != out[j].ContainerPort {
			return out[i].ContainerPort < out[j].ContainerPort
		}
		return out[i].HostIP < out[j].HostIP
	})
	return out
}
