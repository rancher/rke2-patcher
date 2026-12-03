package patcher

import "strings"

// indentWidth is the indentation HelmChartConfig's valuesContent block scalar is written at.
const indentWidth = 4

// isIndented reports whether every non-blank line already carries at least width spaces of
// leading indentation.
func isIndented(lines []string, width int) bool {
	prefix := strings.Repeat(" ", width)
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.HasPrefix(line, prefix) {
			return false
		}
	}
	return true
}

// indent adds width spaces to the front of every non-blank line.
func indent(lines []string, width int) []string {
	prefix := strings.Repeat(" ", width)
	result := make([]string, len(lines))
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			result[i] = line
			continue
		}
		result[i] = prefix + line
	}
	return result
}

// dedent removes width spaces from the front of every non-blank line, but only if every line
// already carries at least that much indentation; otherwise it returns lines unchanged.
func dedent(lines []string, width int) []string {
	if !isIndented(lines, width) {
		return lines
	}
	prefix := strings.Repeat(" ", width)
	result := make([]string, len(lines))
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			result[i] = line
			continue
		}
		result[i] = strings.TrimPrefix(line, prefix)
	}
	return result
}
