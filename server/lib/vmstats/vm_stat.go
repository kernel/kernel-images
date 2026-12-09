package vmstats

import (
	"strconv"
	"strings"
)

func parseVMStatAvailable(data string) int64 {
	lines := strings.Split(data, "\n")
	if len(lines) == 0 {
		return 0
	}
	_, after, ok := strings.Cut(lines[0], "page size of ")
	if !ok {
		return 0
	}
	pageSizeText := strings.TrimSuffix(strings.TrimSpace(after), ")")
	pageSizeText = strings.TrimSuffix(pageSizeText, " bytes")
	pageSize, err := strconv.ParseInt(pageSizeText, 10, 64)
	if err != nil || pageSize <= 0 {
		return 0
	}
	var pages int64
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(name) {
		case "Pages free", "Pages inactive", "Pages purgeable", "Pages speculative":
			value = strings.TrimSuffix(strings.TrimSpace(value), ".")
			if n, err := strconv.ParseInt(value, 10, 64); err == nil {
				pages += n
			}
		}
	}
	return pages * pageSize
}
