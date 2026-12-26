// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
)

// runtimeConfigSuffix names the ConfigMap the operator publishes the
// compiled configuration in: <installation>-runtime.
const runtimeConfigSuffix = "-runtime"

// unloadedConfigReason holds a step while the configuration the
// controller acts on is not the one the operator published.
const unloadedConfigReason = "%s; the step is retried when it is loaded. To check, compare source_digest in /api/v1/runtime-config with config-digest in ConfigMap %s"

// publishedConfig reads the digest of the configuration the operator has
// published. The controller loads its configuration from the mounted copy of
// that ConfigMap, which the kubelet refreshes a minute or more after the
// operator writes it; the API has the published one at once.
type publishedConfig struct {
	maps typedcore.ConfigMapInterface
	name string
}

// ConfigurePublishedConfig makes steps wait until the loaded
// configuration is the one published for the installation. Without it (no
// operator: the configuration comes from files) there is nothing to wait for.
func (c *Controller) ConfigurePublishedConfig(maps typedcore.ConfigMapInterface, installation string) {
	c.published = publishedConfig{maps: maps, name: installation + runtimeConfigSuffix}
}

// PublishedConfig reads the digest the operator published and when it wrote
// it, for /api/v1/runtime-config. configured is false without an operator:
// nothing is published then.
func (c *Controller) PublishedConfig(ctx context.Context) (digest string, at time.Time, configured bool, err error) {
	p := c.published
	if p.maps == nil {
		return "", time.Time{}, false, nil
	}
	cm, err := p.maps.Get(ctx, p.name, metav1.GetOptions{})
	if err != nil {
		return "", time.Time{}, true, err
	}
	// The last write to the ConfigMap, by whichever manager made it.
	at = cm.CreationTimestamp.Time
	for _, f := range cm.ManagedFields {
		if f.Time != nil && f.Time.After(at) {
			at = f.Time.Time
		}
	}
	return strings.TrimSpace(cm.Data["config-digest"]), at, true, nil
}

// unloadedConfig says why the loaded configuration cannot be taken as the
// one in force, or "" when it is: the operator published another one, or
// the configuration files changed and could not be loaded. The params go to
// the audit row of a held step. quiet is a failed reload not yet confirmed:
// the step is held. A held pool resize is visible even then.
func (c *Controller) unloadedConfig(ctx context.Context, incident, step string, pass *passReads) (reason string, params map[string]string, quiet bool) {
	if reason, params := c.unpublishedConfig(ctx, incident, step, pass); reason != "" {
		return reason, params, false
	}
	if failing, confirmed, since, pauseSet := c.configReloadState(); failing {
		reason := configFilesNotLoadedReason
		if pauseSet {
			reason = pauseSetNotWrittenReason
		}
		return reason, map[string]string{"config_reload_failed_since": since.UTC().Format(time.RFC3339)}, !confirmed
	}
	return "", nil, false
}

// digest keeps even a failed read for this pass. Callers at a write
// boundary pass nil to check the publication again.
func (p publishedConfig) digest(ctx context.Context, pass *passReads) (string, error) {
	if pass != nil {
		pass.publication.Do(func() {
			pass.digest, pass.digestErr = p.digest(ctx, nil)
		})
		return pass.digest, pass.digestErr
	}
	cm, err := p.maps.Get(ctx, p.name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(cm.Data["config-digest"]), nil
}

// unpublishedConfig says why the loaded configuration cannot be taken as the
// published one, or "" when it is. It never says "" on a failed read. The
// digests it compared go to the audit row of a held step.
func (c *Controller) unpublishedConfig(ctx context.Context, incident, step string, pass *passReads) (string, map[string]string) {
	p := c.published
	if p.maps == nil {
		return "", nil
	}
	loaded := c.runtimeConfig(ctx).SourceDigest
	digests := map[string]string{"loaded_config_digest": loaded}
	published, err := p.digest(ctx, pass)
	if err != nil {
		reason := c.ownReasonAtStep(incident, step, err)
		if apierrors.IsForbidden(err) {
			// The named ConfigMap gives a more specific permission failure.
			reason = fmt.Sprintf("access to ConfigMap %s was denied; the controller log has the error", p.name)
		}
		return fmt.Sprintf(unloadedConfigReason, "the published configuration cannot be read: "+reason, p.name), digests
	}
	digests["published_config_digest"] = published
	switch {
	case published == "":
		return fmt.Sprintf(unloadedConfigReason, "the published configuration has no digest", p.name), digests
	case loaded != published:
		return fmt.Sprintf(unloadedConfigReason, "the controller has not yet loaded the published configuration", p.name), digests
	}
	return "", nil
}

// publishedConfigNotLoaded reports whether the controller has not yet loaded
// the configuration the operator published. Without an operator there is no
// published configuration to compare. A failed read, and a published
// configuration without a digest, are errors: they say nothing about the
// loaded one.
func (c *Controller) publishedConfigNotLoaded(ctx context.Context) (bool, error) {
	p := c.published
	if p.maps == nil {
		return false, nil
	}
	loaded := c.runtimeConfig(ctx).SourceDigest
	published, err := p.digest(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("read ConfigMap %s: %w", p.name, err)
	}
	if published == "" {
		return false, fmt.Errorf("ConfigMap %s has no config-digest", p.name)
	}
	return loaded != published, nil
}

// holdUnloadedConfig holds a step, before anything decides whether it may
// run, while the loaded configuration is not the published one or the
// changed configuration files could not be loaded: a policy, an approval,
// the execution mode or a maintenance window that was replaced could
// otherwise still start it. The decision is taken again under the new
// configuration once it is loaded; an approval stays recorded. A
// notification step acts on no node and is not held.
func (c *Controller) holdUnloadedConfig(ctx context.Context, inc *types.Incident, step *playbook.Step) bool {
	return c.holdForConfig(ctx, inc, step, c.facts.current())
}

func (c *Controller) holdForConfig(ctx context.Context, inc *types.Incident, step *playbook.Step, pass *passReads) bool {
	if strings.HasPrefix(step.Action, "notify.") {
		return false
	}
	reason, params, quiet := c.unloadedConfig(ctx, inc.ID, step.Name, pass)
	if reason == "" {
		return false
	}
	if quiet {
		return true
	}
	c.deferStep(inc, step, metrics.DeferConfigNotLoaded)
	held := step.Name + " held: " + reason
	if pol, ok := c.automaticPolicyFor(ctx, inc); ok {
		held = step.Name + " held by policy " + pol.Name + ": " + reason
	}
	// A later failure of the files is a new hold to record, with its own time
	// (heldRow.since).
	if c.logOnce.first("config-held/" + inc.ID + "/" + step.Name + "/" + held + params["config_reload_failed_since"]) {
		c.log.Info("holding the step until the configuration in force is loaded", "incident", inc.ID, "step", step.Name, "reason", reason)
	}
	c.holds.note(inc.ID, heldNote{step: step.Name, action: step.Action, text: held, params: params})
	return true
}
