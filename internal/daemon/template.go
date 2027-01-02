package daemon

import (
	"fmt"
	"log/slog"

	"github.com/jimeh/onejob/internal/access/ssh"
	"github.com/jimeh/onejob/internal/config"
)

// TemplateScript returns a script with which an operator prepares a new machine for a disk
// template. It is for the machines of one runner set of a jobs provider, and has no
// credentials.
func TemplateScript(cfg config.Config, provider, runnerSet string) (string, error) {
	p, err := build(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		return "", err
	}
	j, ok := p.jobs[provider]
	if !ok {
		return "", fmt.Errorf("the config has no jobs provider %q", provider)
	}
	if _, ok := j.settings.RunnerSets[runnerSet]; !ok {
		return "", fmt.Errorf("the jobs provider %q has no runner set %q", provider, runnerSet)
	}
	return ssh.TemplateScript(j.provider.TemplateScript(runnerSet)), nil
}
