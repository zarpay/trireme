package pool

import (
	"crypto/rand"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	placeholder = regexp.MustCompile(`\{\{\s*([a-z]+)\s*\}\}`)
	notNameChar = regexp.MustCompile(`[^a-z0-9]+`)
)

type nameValues struct {
	user, host, provider, typ, rand string
	seq                             int
}

func renderName(template string, v nameValues) (string, error) {
	var unknown []string
	name := placeholder.ReplaceAllStringFunc(template, func(m string) string {
		switch key := placeholder.FindStringSubmatch(m)[1]; key {
		case "user":
			return v.user
		case "host":
			return v.host
		case "seq":
			return strconv.Itoa(v.seq)
		case "provider":
			return v.provider
		case "type":
			return v.typ
		case "rand":
			return v.rand
		default:
			unknown = append(unknown, m)
			return m
		}
	})
	if len(unknown) > 0 {
		return "", fmt.Errorf("machines.name %q uses %s: it knows {{user}}, {{host}}, {{seq}}, {{provider}}, {{type}} and {{rand}}", template, strings.Join(unknown, ", "))
	}
	return name, nil
}

// nameSafe turns a user or host name into lowercase letters, digits and -,
// as machine names allow. A host keeps only its first label.
func nameSafe(s string) string {
	s, _, _ = strings.Cut(strings.ToLower(s), ".")
	return strings.Trim(notNameChar.ReplaceAllString(s, "-"), "-")
}

func randomSuffix() string {
	return strings.ToLower(rand.Text()[:6])
}
