package pool

import (
	"context"
	"crypto/rand"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

const nameTries = 5

var (
	placeholder = regexp.MustCompile(`\{\{\s*([a-z]+)\s*\}\}`)
	notNameChar = regexp.MustCompile(`[^a-z0-9]+`)
)

type nameRefusedError struct{ reason string }

func (e *nameRefusedError) Error() string { return e.reason }

func (e *Engine) name(ctx context.Context, p provider.Provider, template, typ string) (string, error) {
	workers, err := e.opts.Jobs.Workers(ctx)
	if err != nil {
		return "", fmt.Errorf("reading workers: %w", err)
	}
	launches, err := e.opts.Store.CountEvents(ctx, KindLaunch)
	if err != nil {
		return "", err
	}
	values := map[string]string{
		"user":     nameSafe(e.opts.Owner.User),
		"host":     nameSafe(e.opts.Owner.Host),
		"provider": p.Name(),
		"type":     typ,
		"seq":      strconv.Itoa(launches + 1),
	}
	tried := []string{}
	reasons := []string{}
	for range nameTries {
		values["rand"] = e.opts.Rand()
		name, err := renderName(template, values)
		if err != nil {
			return "", &nameRefusedError{reason: err.Error()}
		}
		if slices.Contains(tried, name) {
			break
		}
		tried = append(tried, name)
		if err := e.opts.Jobs.CheckName(name); err != nil {
			return "", &nameRefusedError{reason: fmt.Sprintf("machines.name %q gives %v", template, err)}
		}
		why, err := e.taken(ctx, p, workers, name)
		if err != nil {
			return "", err
		}
		if why == "" {
			return name, nil
		}
		reasons = append(reasons, name+" "+why)
	}
	return "", &nameRefusedError{reason: "refused every name machines.name gave, so that no machine loses its own: " + strings.Join(reasons, "; ")}
}

func (e *Engine) taken(ctx context.Context, p provider.Provider, workers []jobsystem.Worker, name string) (string, error) {
	rec, ours, err := e.opts.Store.MachineNamed(ctx, name)
	if err != nil {
		return "", err
	}
	if ours {
		if rec.State != state.MachineRetired {
			return "is in the pool already", nil
		}
		return "", nil
	}
	if slices.ContainsFunc(workers, func(w jobsystem.Worker) bool { return w.Name == name }) {
		return "is a worker in the job system already", nil
	}
	exists, err := p.HasName(ctx, name)
	if err != nil {
		return "", fmt.Errorf("looking up %s at %s: %w", name, p.Name(), err)
	}
	if exists {
		return fmt.Sprintf("exists at %s already", p.Name()), nil
	}
	return "", nil
}

func renderName(template string, values map[string]string) (string, error) {
	unknown := []string{}
	name := placeholder.ReplaceAllStringFunc(template, func(m string) string {
		v, ok := values[placeholder.FindStringSubmatch(m)[1]]
		if !ok {
			unknown = append(unknown, m)
			return m
		}
		return v
	})
	if len(unknown) > 0 {
		return "", fmt.Errorf("machines.name %q uses %s: it knows {{user}}, {{host}}, {{seq}}, {{provider}}, {{type}} and {{rand}}",
			template, strings.Join(unknown, ", "))
	}
	return name, nil
}

func nameSafe(s string) string {
	s, _, _ = strings.Cut(strings.ToLower(s), ".")
	return strings.Trim(notNameChar.ReplaceAllString(s, "-"), "-")
}

func randomSuffix() string {
	return strings.ToLower(rand.Text()[:6])
}
