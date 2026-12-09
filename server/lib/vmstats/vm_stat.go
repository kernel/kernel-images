package vmstats

import (
	"strconv"
	"strings"
)

func parseVMStatAvailable(data string) (int64, bool) {
	header, rest, ok := strings.Cut(data, "\n")
	if !ok {
		return 0, false
	}
	_, after, ok := strings.Cut(header, "page size of ")
	if !ok {
		return 0, false
	}
	pageSizeText := strings.TrimSuffix(strings.TrimSpace(after), ")")
	pageSizeText = strings.TrimSuffix(pageSizeText, " bytes")
	pageSize, err := strconv.ParseInt(pageSizeText, 10, 64)
	if err != nil || pageSize <= 0 {
		return 0, false
	}
	var pages int64
	var found bool
	for _, line := range strings.Split(rest, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(name) {
		case "Pages free", "Pages inactive", "Pages purgeable", "Pages speculative":
			value = strings.TrimSuffix(strings.TrimSpace(value), ".")
			if n, err := strconv.ParseInt(value, 10, 64); err == nil {
				pages += n
				found = true
			}
		}
	}
	if !found {
		return 0, false
	}
	return pages * pageSize, true
}
