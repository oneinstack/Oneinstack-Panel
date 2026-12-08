package scriptregistry

import (
	"strconv"
	"strings"
)

// Keep offline admission consistent with Center's existing comma-AND
// constraints and numeric/prerelease ordering. Empty legacy constraints stay valid.
func panelVersionCompatible(version, constraint string) bool {
	constraint = strings.TrimSpace(constraint)
	if constraint == "" || constraint == "*" {
		return true
	}
	parse := func(value string) ([3]int, string, bool) {
		var numbers [3]int
		value = strings.TrimPrefix(strings.TrimSpace(value), "v")
		if !versionPattern.MatchString(value) {
			return numbers, "", false
		}
		suffix := ""
		if at := strings.IndexAny(value, "-+"); at >= 0 {
			suffix, value = value[at+1:], value[:at]
		}
		for at, part := range strings.Split(value, ".") {
			n, err := strconv.Atoi(part)
			if err != nil {
				return numbers, "", false
			}
			numbers[at] = n
		}
		return numbers, suffix, true
	}
	left, leftSuffix, valid := parse(version)
	if !valid {
		return false
	}
	for _, item := range strings.Split(constraint, ",") {
		item = strings.TrimSpace(item)
		operator := "="
		for _, candidate := range []string{">=", "<=", ">", "<", "="} {
			if strings.HasPrefix(item, candidate) {
				operator, item = candidate, strings.TrimSpace(strings.TrimPrefix(item, candidate))
				break
			}
		}
		right, rightSuffix, valid := parse(item)
		if !valid {
			return false
		}
		comparison := 0
		for at := range left {
			if left[at] < right[at] {
				comparison = -1
				break
			}
			if left[at] > right[at] {
				comparison = 1
				break
			}
		}
		if comparison == 0 && leftSuffix != rightSuffix {
			switch {
			case leftSuffix == "":
				comparison = 1
			case rightSuffix == "":
				comparison = -1
			default:
				comparison = strings.Compare(leftSuffix, rightSuffix)
			}
		}
		matches := map[string]bool{"=": comparison == 0, ">": comparison > 0, ">=": comparison >= 0, "<": comparison < 0, "<=": comparison <= 0}[operator]
		if !matches {
			return false
		}
	}
	return true
}
