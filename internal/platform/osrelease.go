package platform

import (
	"bufio"
	"strings"
)

// ParseOSRelease parses KEY=VALUE lines from an /etc/os-release payload.
func ParseOSRelease(data []byte) map[string]string {
	values := make(map[string]string)
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), "\"'")
		values[strings.TrimSpace(key)] = value
	}
	return values
}

// LinuxDistroFamily returns the canonical distribution family ("debian",
// "fedora", or "rhel") from an /etc/os-release payload, or "" if unrecognized.
func LinuxDistroFamily(data []byte) string {
	values := ParseOSRelease(data)
	return LinuxFamilyFromOSRelease(values)
}

// LinuxFamilyFromOSRelease classifies parsed /etc/os-release fields into
// "debian", "fedora", or "rhel", inspecting only ID and ID_LIKE tokens.
func LinuxFamilyFromOSRelease(values map[string]string) string {
	tokens := strings.Fields(strings.ToLower(values["ID"] + " " + values["ID_LIKE"]))
	for _, token := range tokens {
		switch token {
		case "debian", "ubuntu":
			return "debian"
		case "fedora":
			return "fedora"
		case "rhel", "rocky", "almalinux", "centos", "ol", "oracle":
			return "rhel"
		}
	}
	return ""
}
