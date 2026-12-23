// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// Whether a Managed collector delivers to an External store is read from the
// collector's own counters: the operator cannot ask a store it does not run,
// and does not hold the credential the collector sends.
const (
	// storeExporter is the collector's exporter to the metrics store.
	storeExporter = "otlp_http/store"
	// collectorTelemetryPort serves the collector's own metrics, to the
	// operator only where NetworkPolicy is enforced.
	collectorTelemetryPort = 8888

	// The collector's own metrics that are served and read.
	sentPointsMetric   = "otelcol_exporter_sent_metric_points"
	failedPointsMetric = "otelcol_exporter_send_failed_metric_points"
	queueSizeMetric    = "otelcol_exporter_queue_size"
	uptimeMetric       = "otelcol_process_uptime"

	// deliveryLookPeriod is how often the operator reads the counters.
	deliveryLookPeriod = time.Minute
	// deliveryWindow is how long nothing must be accepted before that means
	// something, and how long an earlier answer stands without a new one.
	deliveryWindow = 3 * time.Minute

	deliveryReadTimeout = 3 * time.Second
	deliveryReadLimit   = 1 << 20

	configDigestAnnotation = "kubeneuron.io/config-digest"
)

// The reasons of ObservabilityStoreReady for a store that only the collector
// writes to.
const (
	deliveringReason             = "Delivering"
	deliveringWithRefusalsReason = "DeliveringWithRefusals"
	notDeliveringReason          = "NotDelivering"
	nothingToDeliverReason       = "NothingToDeliver"
	deliveryUnknownReason        = "DeliveryUnknown"
)

// deliveryWatched reports whether the operator follows what the collector
// delivers: it runs the collector and does not run the store.
func deliveryWatched(installation *kubeneuronv1alpha1.KubeNeuron) bool {
	return collectorMode(installation) == kubeneuronv1alpha1.IntegrationModeManaged &&
		storeMode(installation) == kubeneuronv1alpha1.IntegrationModeExternal
}

// deliverySample is what one read of a collector says of its store exporter.
type deliverySample struct {
	sent, failed float64 // metric points, since the process started
	queue        float64 // batches waiting or being retried
	uptime       float64 // seconds; 0 when the page has none
}

type deliveryVerdict int

const (
	verdictNone deliveryVerdict = iota
	verdictDelivering
	verdictPartly
	verdictRefused
	verdictStuck
	verdictIdle
)

// podDelivery follows one collector Pod over the reads.
type podDelivery struct {
	last   deliverySample
	readAt time.Time
	// quietSince is the last growth of sent, or the first read.
	quietSince time.Time
	// queuedSince is the first of the latest reads that all found a queue.
	queuedSince time.Time
	failedAt    time.Time
	verdict     deliveryVerdict
	// comparedAt is the last read that had an earlier one to compare with.
	comparedAt time.Time
}

// observe compares a read with the one before. A counter that went down, or a
// process younger than the last read, is a new starting point.
func (p *podDelivery) observe(s deliverySample, now time.Time) {
	first := p.readAt.IsZero()
	// A second of slack: the two clocks do not tick alike.
	restarted := s.sent < p.last.sent || s.failed < p.last.failed ||
		(s.uptime > 0 && s.uptime+1 < now.Sub(p.readAt).Seconds())
	before := p.last
	p.last, p.readAt = s, now
	if first || restarted {
		p.quietSince, p.queuedSince, p.failedAt = now, time.Time{}, time.Time{}
	}
	if s.queue <= 0 {
		p.queuedSince = time.Time{}
	} else if p.queuedSince.IsZero() {
		p.queuedSince = now
	}
	if first || restarted {
		return
	}
	p.comparedAt = now
	sent, failed := s.sent > before.sent, s.failed > before.failed
	if sent {
		p.quietSince = now
	}
	if failed {
		p.failedAt = now
	}
	switch {
	case sent && failed:
		p.verdict = verdictPartly
	case sent:
		p.verdict = verdictDelivering
	case failed:
		// The collector gives a batch up after retrying it for a while:
		// with a queue still there, that is the same trouble going on.
		if p.verdict != verdictStuck || s.queue <= 0 {
			p.verdict = verdictRefused
		}
	case now.Sub(p.quietSince) < deliveryWindow:
	case !p.queuedSince.IsZero() && now.Sub(p.queuedSince) >= deliveryWindow:
		p.verdict = verdictStuck
	case s.queue <= 0 && now.Sub(p.failedAt) >= deliveryWindow:
		p.verdict = verdictIdle
	}
}

// deliveryState is what the operator remembers of one installation between
// the reads. It is lost with the operator; the condition is not.
type deliveryState struct {
	uid        types.UID
	generation int64
	lookedAt   time.Time
	// judgedAt is the last look at which every Pod could be judged, or the
	// first look.
	judgedAt  time.Time
	pods      map[types.UID]*podDelivery
	condition metav1.Condition
}

var (
	errDeliveryRead  = errors.New("the collector did not answer with its counters")
	errDeliveryNames = errors.New("the collector's answer has no counters of the store exporter")
)

// storeDelivery is the ObservabilityStoreReady condition of an External store
// behind the Managed collector. It repeats nothing it read: no address, no
// label, no error.
func (r *KubeNeuronReconciler) storeDelivery(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) *metav1.Condition {
	now := time.Now
	if r.deliveryNow != nil {
		now = r.deliveryNow
	}
	read := readCollectorCounters
	if r.deliveryRead != nil {
		read = r.deliveryRead
	}
	at := now()
	state := r.deliveryStateOf(installation, at)
	if state.generation == installation.Generation && !state.lookedAt.IsZero() && at.Sub(state.lookedAt) < deliveryLookPeriod-10*time.Second {
		// Many passes come close together; one look a minute is enough.
		return state.condition.DeepCopy()
	}

	// The Pods of the present configuration: another may name another store.
	pods, listErr := r.collectorPods(ctx, installation)
	unread := listErr != nil || len(pods) == 0
	unnamed := false
	readCtx, cancel := context.WithTimeout(ctx, deliveryReadTimeout)
	defer cancel()
	seen := map[types.UID]*podDelivery{}
	for i := range pods {
		pod := state.pods[pods[i].UID]
		if pod == nil {
			pod = &podDelivery{}
		}
		seen[pods[i].UID] = pod
		page, err := read(readCtx, "http://"+net.JoinHostPort(pods[i].Status.PodIP, strconv.Itoa(collectorTelemetryPort))+"/metrics")
		var sample deliverySample
		if err == nil {
			sample, err = parseDeliverySample(page)
		}
		switch {
		case errors.Is(err, errDeliveryNames):
			unnamed = true
			// Zero is where a count that appears later starts from. Until
			// then it says nothing, whatever the queue holds.
			pod.observe(deliverySample{uptime: sample.uptime}, now())
			pod.verdict, pod.comparedAt = verdictNone, time.Time{}
		case err != nil:
			unread = true
		default:
			pod.observe(sample, now())
		}
	}
	if listErr == nil {
		state.pods = seen
	}

	verdict, fresh := verdictNone, len(pods) > 0
	for _, pod := range seen {
		if pod.comparedAt.Before(at) {
			fresh = false
		}
		if at.Sub(pod.comparedAt) >= deliveryWindow {
			pod.verdict = verdictNone
		}
	}
	// The worst of the Pods speaks for all of them.
worst:
	for _, candidate := range []deliveryVerdict{verdictRefused, verdictStuck, verdictNone, verdictIdle, verdictPartly, verdictDelivering} {
		for _, pod := range seen {
			if pod.verdict == candidate {
				verdict = candidate
				break worst
			}
		}
	}
	if fresh && verdict != verdictNone {
		state.judgedAt = at
	}

	standing := standingDelivery(installation, state)
	var condition metav1.Condition
	switch {
	case verdict != verdictNone:
		condition = deliveryCondition(verdict)
	case standing != nil && at.Sub(state.judgedAt) < deliveryWindow:
		// One read without an answer, or a new collector Pod or operator:
		// what was last seen stands until there is something to compare.
		condition = *standing
	default:
		condition = metav1.Condition{Status: metav1.ConditionUnknown, Reason: deliveryUnknownReason}
		switch {
		case unread:
			condition.Message = "the operator could not read the collector's delivery counters, so it does not know whether metrics reach the store. See ObservabilityCollectorReady, and check that a NetworkPolicy does not block the operator"
		case unnamed:
			condition.Message = "the collector does not report the delivery counters the operator reads, so the operator does not know whether metrics reach the store. A store that has not answered yet or a custom collector image can be the cause"
		default:
			condition.Message = "the operator does not know yet whether metrics reach the store: it compares several reads of the collector's delivery counters"
		}
	}
	state.generation, state.lookedAt, state.condition = installation.Generation, at, condition
	return condition.DeepCopy()
}

// standingDelivery is the last answer for this generation, from memory or
// from the status an earlier operator wrote. An answer that was not read from
// the collector, as older operators gave, does not stand.
func standingDelivery(installation *kubeneuronv1alpha1.KubeNeuron, state *deliveryState) *metav1.Condition {
	last := meta.FindStatusCondition(installation.Status.Conditions, storeReadyCondition)
	if state.generation == installation.Generation && state.condition.Reason != "" {
		last = &state.condition
	} else if last == nil || last.ObservedGeneration != installation.Generation {
		return nil
	}
	switch last.Reason {
	case deliveringReason, deliveringWithRefusalsReason, notDeliveringReason, nothingToDeliverReason:
		return &metav1.Condition{Status: last.Status, Reason: last.Reason, Message: last.Message}
	}
	return nil
}

func deliveryCondition(verdict deliveryVerdict) metav1.Condition {
	switch verdict {
	case verdictDelivering:
		return metav1.Condition{Status: metav1.ConditionTrue, Reason: deliveringReason,
			Message: "the store accepts the metrics the collector sends"}
	case verdictPartly:
		return metav1.Condition{Status: metav1.ConditionTrue, Reason: deliveringWithRefusalsReason,
			Message: "the store accepts metrics from the collector, but part of the data was refused or given up and is lost. The collector's log says why"}
	case verdictRefused:
		return metav1.Condition{Status: metav1.ConditionFalse, Reason: notDeliveringReason,
			Message: "the store accepts no metrics from the collector: what it sent was refused or given up and is lost. Check the store's endpoint and credential. The collector's log says why"}
	case verdictStuck:
		return metav1.Condition{Status: metav1.ConditionFalse, Reason: notDeliveringReason,
			Message: "the store has accepted no metrics from the collector for 3 minutes. The collector keeps retrying. Check the store's endpoint and credential, and that the collector can reach it. The collector's log says why"}
	default:
		return metav1.Condition{Status: metav1.ConditionUnknown, Reason: nothingToDeliverReason,
			Message: "the collector has had no metrics to send for 3 minutes, so the operator does not know whether the store accepts them"}
	}
}

// collectorPods lists the Ready Pods of the installation's collector that run
// its present configuration. The operator may not read ReplicaSets: a Pod is
// the Deployment's by its labels and by the name of the ReplicaSet that
// controls it.
func (r *KubeNeuronReconciler) collectorPods(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) ([]corev1.Pod, error) {
	config, err := collectorConfig(installation)
	if err != nil {
		return nil, err
	}
	digest := sha256Hex([]byte(config))
	pods, err := r.podsWithLabels(ctx, installation.Spec.Namespace, resourceLabels(installation, collectorComponent))
	if err != nil {
		return nil, err
	}
	var own []corev1.Pod
	for _, pod := range pods {
		owner := metav1.GetControllerOf(&pod)
		hash := pod.Labels["pod-template-hash"]
		if owner == nil || owner.Kind != "ReplicaSet" || hash == "" || owner.Name != collectorName(installation)+"-"+hash ||
			pod.DeletionTimestamp != nil || !podConditionReady(&pod) || pod.Status.PodIP == "" ||
			pod.Annotations[configDigestAnnotation] != digest {
			continue
		}
		own = append(own, pod)
	}
	return own, nil
}

func (r *KubeNeuronReconciler) deliveryStateOf(installation *kubeneuronv1alpha1.KubeNeuron, now time.Time) *deliveryState {
	r.deliveryMu.Lock()
	defer r.deliveryMu.Unlock()
	if r.delivery == nil {
		r.delivery = map[string]*deliveryState{}
	}
	state := r.delivery[installation.Name]
	if state == nil || state.uid != installation.UID {
		state = &deliveryState{uid: installation.UID, judgedAt: now}
		r.delivery[installation.Name] = state
	}
	return state
}

// forgetDelivery drops what is remembered of an installation whose store the
// operator does not follow, or that is gone.
func (r *KubeNeuronReconciler) forgetDelivery(name string) {
	r.deliveryMu.Lock()
	defer r.deliveryMu.Unlock()
	delete(r.delivery, name)
}

// deliveryClient asks a Pod directly: never through a proxy from the
// environment, and never where an answer points to.
var deliveryClient = &http.Client{
	Timeout:       deliveryReadTimeout,
	Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func readCollectorCounters(ctx context.Context, url string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errDeliveryRead
	}
	response, err := deliveryClient.Do(request)
	if err != nil {
		return nil, errDeliveryRead
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, errDeliveryRead
	}
	page, err := io.ReadAll(io.LimitReader(response.Body, deliveryReadLimit+1))
	if err != nil || len(page) > deliveryReadLimit {
		return nil, errDeliveryRead
	}
	return page, nil
}

// parseDeliverySample takes the store exporter's numbers from a page in the
// Prometheus text format. Collector versions differ in the "_total" of the
// counters. The collector counts what was sent, zero included, with the first
// batch it is done with: without that count the page is no answer, and the
// uptime is all the sample holds. A failed count that is not there is zero.
func parseDeliverySample(page []byte) (deliverySample, error) {
	var sample deliverySample
	counted := false
	for line := range bytes.Lines(page) {
		name, exporter, value, ok := parseSeries(strings.TrimSpace(string(line)))
		if !ok {
			continue
		}
		name = strings.TrimSuffix(name, "_total")
		if name == uptimeMetric || name == uptimeMetric+"_seconds" {
			sample.uptime = value
			continue
		}
		if exporter != storeExporter {
			continue
		}
		switch name {
		case sentPointsMetric:
			sample.sent += value
			counted = true
		case failedPointsMetric:
			sample.failed += value
		case queueSizeMetric:
			sample.queue += value
		}
	}
	if !counted {
		return deliverySample{uptime: sample.uptime}, errDeliveryNames
	}
	return sample, nil
}

// parseSeries splits a line `name{label="value",…} number` and returns the
// value of the label "exporter".
func parseSeries(line string) (name, exporter string, value float64, ok bool) {
	end := strings.IndexAny(line, "{ \t")
	if end <= 0 || line[0] == '#' {
		return "", "", 0, false
	}
	name, rest := line[:end], line[end:]
	if rest[0] == '{' {
		rest = rest[1:]
		for {
			rest = strings.TrimLeft(rest, ", \t")
			if strings.HasPrefix(rest, "}") {
				rest = rest[1:]
				break
			}
			label, quoted, found := strings.Cut(rest, `="`)
			if !found {
				return "", "", 0, false
			}
			closing := 0
			for closing < len(quoted) && quoted[closing] != '"' {
				if quoted[closing] == '\\' {
					closing++
				}
				closing++
			}
			if closing >= len(quoted) {
				return "", "", 0, false
			}
			if label == "exporter" {
				exporter = quoted[:closing]
			}
			rest = quoted[closing+1:]
		}
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", "", 0, false
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return "", "", 0, false
	}
	return name, exporter, value, true
}
