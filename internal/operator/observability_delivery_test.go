// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

func externalStoreBehindCollector() *kubeneuronv1alpha1.KubeNeuron {
	kn := managedObservability(testKubeNeuron())
	kn.Spec.Observability.Store = &kubeneuronv1alpha1.MetricsStoreSpec{OTLPEndpointSpec: kubeneuronv1alpha1.OTLPEndpointSpec{
		Mode: kubeneuronv1alpha1.IntegrationModeExternal, Endpoint: "https://store.example/opentelemetry",
	}}
	return kn
}

// collectorPage is a page of a collector's own metrics. A negative number
// leaves the series out, as the collector does before the first count.
func collectorPage(suffix string, sent, failed, queue, uptime float64) string {
	page := "# HELP otelcol_exporter_queue_size Current size\n# TYPE otelcol_exporter_queue_size gauge\n"
	add := func(name, labels string, value float64) {
		if value >= 0 {
			page += fmt.Sprintf("%s{%s} %g\n", name, labels, value)
		}
	}
	const store = `exporter="otlp_http/store",otel_scope_version=""`
	add("otelcol_exporter_sent_metric_points"+suffix, store, sent)
	add("otelcol_exporter_send_failed_metric_points"+suffix, store, failed)
	add("otelcol_exporter_queue_size", `data_type="metrics",`+store, queue)
	add("otelcol_process_uptime"+suffix, `otel_scope_version=""`, uptime)
	return page
}

func TestParseDeliverySample(t *testing.T) {
	want := deliverySample{sent: 12, failed: 3, queue: 2, uptime: 90}
	for _, suffix := range []string{"", "_total"} {
		got, err := parseDeliverySample([]byte(collectorPage(suffix, 12, 3, 2, 90)))
		if err != nil || got != want {
			t.Errorf("suffix %q: %+v, %v, want %+v", suffix, got, err, want)
		}
	}
	got, err := parseDeliverySample([]byte(
		"otelcol_process_uptime_seconds_total 90\n" +
			`otelcol_exporter_sent_metric_points{url_path="a\"} 5,exporter=\"x",exporter="otlp_http/store"} 1.2e1 1766400000000` + "\n" +
			`otelcol_exporter_sent_metric_points{exporter="otlp_http/other"} 500` + "\n" +
			`otelcol_exporter_sent_metric_points{note="exporter=\"otlp_http/store\"",exporter="debug"} 500` + "\n" +
			`otelcol_exporter_send_failed_metric_points{error_type="a",exporter="otlp_http/store"} 1` + "\n" +
			`otelcol_exporter_send_failed_metric_points{error_type="b",exporter="otlp_http/store"} 2` + "\n" +
			`otelcol_exporter_queue_size{exporter="otlp_http/store"} 2` + "\n" +
			`otelcol_exporter_queue_size{exporter="otlp_http/store"} NaN` + "\n" +
			`otelcol_exporter_queue_size{exporter="otlp_http/store` + "\n"))
	if err != nil || got != want {
		t.Errorf("mixed page: %+v, %v, want %+v", got, err, want)
	}
	for _, page := range []string{"", "<html>", "{", "a{", `a{b="\`, "otelcol_process_uptime 4\n",
		`otelcol_exporter_queue_size{exporter="otlp_http/store"} 1`, `renamed_sent{exporter="otlp_http/store"} 1`,
		`otelcol_exporter_send_failed_metric_points{exporter="otlp_http/store"} 1`} {
		if _, err := parseDeliverySample([]byte(page)); !errors.Is(err, errDeliveryNames) {
			t.Errorf("page %q: err = %v, want errDeliveryNames", page, err)
		}
	}
}

func TestReadCollectorCounters(t *testing.T) {
	const canary = "canary-value"
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	followed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("page")) })
	mux.HandleFunc("/moved", func(w http.ResponseWriter, req *http.Request) { http.Redirect(w, req, "/target", http.StatusFound) })
	mux.HandleFunc("/target", func(http.ResponseWriter, *http.Request) { followed = true })
	mux.HandleFunc("/error", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, canary, http.StatusInternalServerError) })
	mux.HandleFunc("/large", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, deliveryReadLimit+1)) })
	mux.HandleFunc("/slow", func(_ http.ResponseWriter, req *http.Request) { <-req.Context().Done() })
	server := httptest.NewServer(mux)
	defer server.Close()
	if page, err := readCollectorCounters(context.Background(), server.URL+"/metrics"); err != nil || string(page) != "page" {
		t.Errorf("page = %q, %v", page, err)
	}
	for _, path := range []string{"/moved", "/error", "/large", "/slow"} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		page, err := readCollectorCounters(ctx, server.URL+path)
		cancel()
		if !errors.Is(err, errDeliveryRead) || err.Error() != errDeliveryRead.Error() || page != nil {
			t.Errorf("%s: %d bytes, err = %v", path, len(page), err)
		}
	}
	if followed {
		t.Error("the read followed a redirect")
	}
	if deliveryClient.Timeout != deliveryReadTimeout || deliveryClient.Transport.(*http.Transport).Proxy != nil {
		t.Error("the client has no fixed timeout or uses a proxy")
	}
}

// deliveryRun drives storeDelivery with a clock and answers of its own.
type deliveryRun struct {
	t          *testing.T
	kn         *kubeneuronv1alpha1.KubeNeuron
	client     client.Client
	reconciler *KubeNeuronReconciler
	now        time.Time
	pages      map[string]string // by Pod IP; none is no answer
	reads      int
}

func newDeliveryRun(t *testing.T, pods ...client.Object) *deliveryRun {
	t.Helper()
	run := &deliveryRun{t: t, kn: externalStoreBehindCollector(), now: time.Unix(1_800_000_000, 0), pages: map[string]string{}}
	if len(pods) == 0 {
		pods = []client.Object{collectorPod(t, run.kn, "a", "10.0.0.1")}
	}
	run.client, run.reconciler = reconcileObservabilityFixture(t, run.kn, pods...)
	run.wire()
	return run
}

func (d *deliveryRun) wire() {
	d.reconciler.deliveryNow = func() time.Time { return d.now }
	d.reconciler.deliveryRead = func(_ context.Context, url string) ([]byte, error) {
		d.reads++
		page, ok := d.pages[strings.TrimSuffix(strings.TrimPrefix(url, "http://"), ":8888/metrics")]
		if !ok {
			return nil, errDeliveryRead
		}
		return []byte(page), nil
	}
}

// restartOperator loses the memory of the reads and keeps the status.
func (d *deliveryRun) restartOperator() {
	d.reconciler = &KubeNeuronReconciler{Client: d.client, Scheme: d.reconciler.Scheme}
	d.wire()
}

func (d *deliveryRun) look(after time.Duration, status metav1.ConditionStatus, reason string) string {
	d.t.Helper()
	d.now = d.now.Add(after)
	condition := d.reconciler.storeDelivery(context.Background(), d.kn)
	applyObservabilityConditions(d.kn, []observabilityCondition{{storeReadyCondition, condition}})
	if condition.Status != status || condition.Reason != reason {
		d.t.Errorf("condition = %s %s (%s), want %s %s", condition.Status, condition.Reason, condition.Message, status, reason)
	}
	return condition.Message
}

func (d *deliveryRun) page(sent, failed, queue, uptime float64) {
	d.pages["10.0.0.1"] = collectorPage("", sent, failed, queue, uptime)
}

func collectorPod(t *testing.T, kn *kubeneuronv1alpha1.KubeNeuron, name, ip string) *corev1.Pod {
	t.Helper()
	config, err := collectorConfig(kn)
	if err != nil {
		t.Fatal(err)
	}
	labels := resourceLabels(kn, collectorComponent)
	labels["pod-template-hash"] = "abc"
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: kn.Spec.Namespace, UID: types.UID("uid-" + name), Labels: labels,
			Annotations: map[string]string{configDigestAnnotation: sha256Hex([]byte(config))},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: collectorName(kn) + "-abc",
				UID: "rs", Controller: ptr.To(true)}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

const (
	condTrue    = metav1.ConditionTrue
	condFalse   = metav1.ConditionFalse
	condUnknown = metav1.ConditionUnknown
)

func TestStoreDeliveryGood(t *testing.T) {
	d := newDeliveryRun(t)
	d.page(100, -1, 0, 20)
	d.look(0, condUnknown, "DeliveryUnknown")
	d.page(200, -1, 0, 80)
	d.look(time.Minute, condTrue, "Delivering")
	// Several passes in a minute make one look.
	reads := d.reads
	d.look(time.Second, condTrue, "Delivering")
	if d.reads != reads {
		t.Error("a pass a second later read the counters again")
	}
	d.page(300, 5, 0, 140)
	d.look(time.Minute, condTrue, "DeliveringWithRefusals")
	d.page(400, 5, 0, 200)
	d.look(time.Minute, condTrue, "Delivering")
}

func TestStoreDeliveryRefusedThenFixed(t *testing.T) {
	d := newDeliveryRun(t)
	d.page(0, 100, 0, 20)
	d.look(0, condUnknown, "DeliveryUnknown")
	d.page(0, 200, 0, 80)
	d.look(time.Minute, condFalse, "NotDelivering")
	d.page(100, 200, 0, 140)
	d.look(time.Minute, condTrue, "Delivering")
}

func TestStoreDeliveryUnreachable(t *testing.T) {
	d := newDeliveryRun(t)
	d.page(100, -1, 0, 20)
	d.look(0, condUnknown, "DeliveryUnknown")
	d.page(200, -1, 0, 80)
	d.look(time.Minute, condTrue, "Delivering")
	// The store goes away: a queue for three minutes, and no point accepted.
	for i := range 3 {
		d.page(200, -1, float64(i+1), float64(140+60*i))
		d.look(time.Minute, condTrue, "Delivering")
	}
	d.page(200, -1, 4, 320)
	if message := d.look(time.Minute, condFalse, "NotDelivering"); !strings.Contains(message, "keeps retrying") {
		t.Errorf("message = %q, want that the collector keeps retrying", message)
	}
	// It gives the oldest data up and goes on.
	d.page(200, 50, 4, 380)
	if message := d.look(time.Minute, condFalse, "NotDelivering"); !strings.Contains(message, "keeps retrying") {
		t.Errorf("message = %q after data was given up", message)
	}
}

// Until the collector is done with its first batch, only the queue shows: that
// alone never means False. The first count then says it at once.
func TestStoreDeliveryNeverReached(t *testing.T) {
	d := newDeliveryRun(t)
	for i := range 6 {
		d.page(-1, -1, float64(i+1), float64(20+60*i))
		if message := d.look(time.Minute, condUnknown, "DeliveryUnknown"); !strings.Contains(message, "has not answered yet") {
			t.Errorf("message = %q", message)
		}
	}
	d.page(0, 50, 6, 380)
	d.look(time.Minute, condFalse, "NotDelivering")
}

// The read interval is on a page of the docs, the window in the texts. A look
// waits for the collector inside a reconcile, so its limit is short.
func TestDeliveryTimes(t *testing.T) {
	if deliveryLookPeriod != time.Minute || deliveryWindow != 3*time.Minute || deliveryReadTimeout != 3*time.Second {
		t.Errorf("look period %v, window %v, read limit %v, want 1m, 3m and 3s", deliveryLookPeriod, deliveryWindow, deliveryReadTimeout)
	}
	d := newDeliveryRun(t)
	d.reconciler.deliveryRead = func(ctx context.Context, _ string) ([]byte, error) {
		d.reads++
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 3*time.Second {
			t.Errorf("a look reads with deadline %v (set: %v), want at most 3s ahead", deadline, ok)
		}
		return nil, errDeliveryRead
	}
	d.look(0, condUnknown, "DeliveryUnknown")
	if d.reads != 1 {
		t.Errorf("%d reads, want 1", d.reads)
	}
	for _, verdict := range []deliveryVerdict{verdictStuck, verdictIdle} {
		if message := deliveryCondition(verdict).Message; !strings.Contains(message, "for 3 minutes") {
			t.Errorf("message = %q", message)
		}
	}
}

func TestStoreDeliveryNothingToSend(t *testing.T) {
	d := newDeliveryRun(t)
	d.page(100, -1, 0, 20)
	d.look(0, condUnknown, "DeliveryUnknown")
	d.page(200, -1, 0, 80)
	d.look(time.Minute, condTrue, "Delivering")
	for i, want := range []string{"Delivering", "Delivering", "NothingToDeliver"} {
		status := condTrue
		if want == "NothingToDeliver" {
			status = condUnknown
		}
		d.page(200, -1, 0, float64(140+60*i))
		d.look(time.Minute, status, want)
	}
}

// A failure counts for the whole window: silence after it, with an empty queue,
// is not yet a collector with nothing to send.
func TestStoreDeliverySilenceAfterFailure(t *testing.T) {
	d := newDeliveryRun(t)
	d.page(100, 0, 0, 20)
	d.look(0, condUnknown, "DeliveryUnknown")
	// Longer than the window, so that the last accepted point is no reason.
	for i := range 4 {
		d.page(100, float64(10*(i+1)), 0, float64(80+60*i))
		d.look(time.Minute, condFalse, "NotDelivering")
	}
	for i := range 2 {
		d.page(100, 40, 0, float64(320+60*i))
		d.look(time.Minute, condFalse, "NotDelivering")
	}
	d.page(100, 40, 0, 440)
	d.look(time.Minute, condUnknown, "NothingToDeliver")
}

func TestStoreDeliveryWithoutAnswer(t *testing.T) {
	for _, before := range []struct {
		sent, failed float64
		status       metav1.ConditionStatus
		reason       string
	}{{200, 0, condTrue, "Delivering"}, {100, 9, condFalse, "NotDelivering"}} {
		d := newDeliveryRun(t)
		d.page(100, 0, 0, 20)
		d.look(0, condUnknown, "DeliveryUnknown")
		d.page(before.sent, before.failed, 0, 80)
		d.look(time.Minute, before.status, before.reason)
		// A read that times out changes nothing; no answer for long does.
		clear(d.pages)
		d.look(time.Minute, before.status, before.reason)
		d.look(time.Minute, before.status, before.reason)
		d.look(time.Minute, condUnknown, "DeliveryUnknown")
		d.look(time.Minute, condUnknown, "DeliveryUnknown")
	}
	// Never answered: never False.
	d := newDeliveryRun(t)
	for range 6 {
		d.look(time.Minute, condUnknown, "DeliveryUnknown")
	}
}

func TestStoreDeliveryWithoutTheNames(t *testing.T) {
	const queue = `otelcol_exporter_queue_size{exporter="otlp_http/store"} 7` + "\n"
	const failed = `otelcol_exporter_send_failed_metric_points{exporter="otlp_http/store"} `
	for name, page := range map[string]func(i int) string{
		"renamed":                      func(i int) string { return fmt.Sprintf("other_sent{exporter=\"otlp_http/store\"} %d\n", i) },
		"renamed, with a queue":        func(int) string { return queue },
		"sent renamed, failures count": func(i int) string { return fmt.Sprintf("%s%s%d\n", queue, failed, i) },
	} {
		t.Run(name, func(t *testing.T) {
			d := newDeliveryRun(t)
			for i := range 8 {
				d.pages["10.0.0.1"] = page(i)
				if message := d.look(time.Minute, condUnknown, "DeliveryUnknown"); !strings.Contains(message, "custom collector image") {
					t.Errorf("message = %q", message)
				}
			}
		})
	}
}

func TestStoreDeliveryCollectorRestart(t *testing.T) {
	for name, page := range map[string][4]float64{
		"lower count":          {50, 0, 0, -1},
		"counters gone":        {-1, -1, 0, -1},
		"higher, younger":      {900, 700, 0, 30},
		"failed count lower":   {200, -1, 0, -1},
		"new and failing only": {200, 30, 0, 30},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDeliveryRun(t)
			d.page(100, 20, 0, 1000)
			d.look(0, condUnknown, "DeliveryUnknown")
			d.page(200, 20, 0, 1060)
			d.look(time.Minute, condTrue, "Delivering")
			d.page(page[0], page[1], page[2], page[3])
			d.look(time.Minute, condTrue, "Delivering")
			if verdict := d.reconciler.delivery["fleet"].pods["uid-a"]; !verdict.comparedAt.Before(d.now) {
				t.Error("a new process was compared with the one before")
			}
		})
	}
}

func TestStoreDeliveryOperatorRestart(t *testing.T) {
	d := newDeliveryRun(t)
	d.page(0, 100, 0, 20)
	d.look(0, condUnknown, "DeliveryUnknown")
	d.page(0, 200, 0, 80)
	d.look(time.Minute, condFalse, "NotDelivering")
	d.restartOperator()
	d.page(0, 300, 0, 100)
	d.look(20*time.Second, condFalse, "NotDelivering")
	d.page(100, 300, 0, 160)
	d.look(time.Minute, condTrue, "Delivering")
	// With another generation the status answers for another store.
	d.restartOperator()
	d.kn.Generation++
	d.look(time.Minute, condUnknown, "DeliveryUnknown")
}

// An operator from before this check wrote True without having looked.
func TestStoreDeliveryDoesNotTrustAnUncheckedCondition(t *testing.T) {
	d := newDeliveryRun(t)
	applyObservabilityConditions(d.kn, []observabilityCondition{{storeReadyCondition, externalOrDisabled(kubeneuronv1alpha1.IntegrationModeExternal, "metrics store")}})
	d.page(100, 0, 0, 20)
	d.look(0, condUnknown, "DeliveryUnknown")
}

func TestStoreDeliverySeveralPods(t *testing.T) {
	kn := externalStoreBehindCollector()
	for _, c := range []struct {
		name   string
		second string
		status metav1.ConditionStatus
		reason string
	}{
		{"both deliver", collectorPage("", 9, 0, 0, 80), condTrue, "Delivering"},
		{"one refused", collectorPage("", 1, 9, 0, 80), condFalse, "NotDelivering"},
		{"one partly", collectorPage("", 9, 9, 0, 80), condTrue, "DeliveringWithRefusals"},
		{"one without an answer", "", condUnknown, "DeliveryUnknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newDeliveryRun(t, collectorPod(t, kn, "a", "10.0.0.1"), collectorPod(t, kn, "b", "fd00::2"))
			d.page(1, 0, 0, 20)
			d.pages["[fd00::2]"] = collectorPage("", 1, 0, 0, 20)
			d.look(0, condUnknown, "DeliveryUnknown")
			d.page(100, 0, 0, 80)
			d.pages["[fd00::2]"] = c.second
			d.look(time.Minute, c.status, c.reason)
		})
	}
}

func TestStoreDeliveryAsksOnlyItsOwnPods(t *testing.T) {
	kn := externalStoreBehindCollector()
	change := func(name string, edit func(*corev1.Pod)) client.Object {
		pod := collectorPod(t, kn, name, "10.0.0.9")
		edit(pod)
		return pod
	}
	d := newDeliveryRun(t,
		change("not-ready", func(p *corev1.Pod) { p.Status.Conditions[0].Status = corev1.ConditionFalse }),
		change("no-owner", func(p *corev1.Pod) { p.OwnerReferences = nil }),
		change("another-owner", func(p *corev1.Pod) { p.OwnerReferences[0].Name = "other-abc" }),
		change("a-job", func(p *corev1.Pod) { p.OwnerReferences[0].Kind = "Job" }),
		change("another-hash", func(p *corev1.Pod) { p.Labels["pod-template-hash"] = "def" }),
		change("another-installation", func(p *corev1.Pod) { p.Labels["app.kubernetes.io/instance"] = "other" }),
		change("another-namespace", func(p *corev1.Pod) { p.Namespace = "other" }),
		change("earlier-configuration", func(p *corev1.Pod) { p.Annotations[configDigestAnnotation] = "old" }),
		change("no-address", func(p *corev1.Pod) { p.Status.PodIP = "" }),
	)
	d.look(0, condUnknown, "DeliveryUnknown")
	d.look(time.Minute, condUnknown, "DeliveryUnknown")
	if d.reads != 0 {
		t.Errorf("%d reads of Pods that are not the collector's", d.reads)
	}
}

// Nothing the collector's page says may reach the status or an Event.
func TestStoreDeliveryRepeatsNothingItRead(t *testing.T) {
	const canary = "canary-value"
	d := newDeliveryRun(t)
	junk := "# HELP x " + canary + "\n" + `otelcol_exporter_sent_metric_points{exporter="otlp_http/store",server_address="` + canary + `"} ` + canary + "\n"
	for _, numbers := range [][3]float64{{1, 0, 0}, {2, 0, 0}, {2, 1, 0}, {3, 2, 0}, {3, 2, 1}, {3, 2, 1}, {3, 2, 1}, {3, 2, 1}, {3, 2, 0}, {3, 2, 0}} {
		d.now = d.now.Add(time.Minute)
		d.pages["10.0.0.1"] = junk + collectorPage("", numbers[0], numbers[1], numbers[2], -1)
		condition := d.reconciler.storeDelivery(context.Background(), d.kn)
		if text := condition.Reason + condition.Message; strings.Contains(text, canary) || strings.Contains(text, "store.example") || strings.Contains(text, "10.0.0.1") {
			t.Errorf("the condition repeats what was read: %q", text)
		}
	}
}

func TestReconcileReportsDelivery(t *testing.T) {
	ctx := context.Background()
	d := newDeliveryRun(t)
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: "fleet"}}
	pass := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		t.Helper()
		if _, err := d.reconciler.Reconcile(ctx, request); err != nil {
			t.Fatal(err)
		}
		var kn kubeneuronv1alpha1.KubeNeuron
		if err := d.client.Get(ctx, request.NamespacedName, &kn); err != nil {
			t.Fatal(err)
		}
		c := meta.FindStatusCondition(kn.Status.Conditions, storeReadyCondition)
		if c == nil || c.Status != status || c.Reason != reason {
			t.Fatalf("condition = %+v, want %s %s", c, status, reason)
		}
		return *c
	}
	d.page(1, 0, 0, 20)
	pass(condUnknown, "DeliveryUnknown")
	d.now = d.now.Add(time.Minute)
	d.page(2, 0, 0, 80)
	pass(condTrue, "Delivering")
	if err := d.client.Delete(ctx, d.kn.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	if len(d.reconciler.delivery) != 0 {
		t.Error("a deleted installation is still remembered")
	}
}

// The counters are served, and the operator admitted to them, only where it
// reads them.
func TestCollectorTelemetryScope(t *testing.T) {
	watched := externalStoreBehindCollector()
	metrics := func(kn *kubeneuronv1alpha1.KubeNeuron) map[string]any {
		service := decodeCollectorConfig(t, kn)["service"].(map[string]any)
		return service["telemetry"].(map[string]any)["metrics"].(map[string]any)
	}
	// No other metric is served, and no label but the exporter's name: the
	// collector's own labels hold the store's host and path.
	served := ""
	for _, name := range []string{"otelcol_exporter_sent_metric_points", "otelcol_exporter_send_failed_metric_points",
		"otelcol_exporter_queue_size", "otelcol_process_uptime"} {
		served += " map[selector:map[instrument_name:" + name + "] stream:map[attribute_keys:map[included:[exporter]]]]"
	}
	if got, want := fmt.Sprint(metrics(watched)), "map[level:detailed readers:[map[pull:map[exporter:map[prometheus:map[host:0.0.0.0 port:8888]]]]]"+
		" views:[map[selector:map[instrument_name:*] stream:map[aggregation:map[drop:map[]]]]"+served+"]]"; got != want {
		t.Errorf("telemetry:\n got: %s\nwant: %s", got, want)
	}
	policy, err := collectorNetworkPolicy(watched, "operator-ns", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.Ingress) != 2 || len(policy.Spec.Ingress[1].From) != 1 || len(policy.Spec.Ingress[1].Ports) != 1 ||
		policy.Spec.Ingress[1].Ports[0].Port.IntValue() != collectorTelemetryPort ||
		policy.Spec.Ingress[1].From[0].PodSelector.MatchLabels["app.kubernetes.io/component"] != "operator" ||
		policy.Spec.Ingress[1].From[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "operator-ns" {
		t.Errorf("ingress = %+v", policy.Spec.Ingress)
	}
	if got := settledRequeue(watched); got != deliveryLookPeriod {
		t.Errorf("requeue = %v, want %v", got, deliveryLookPeriod)
	}
	for _, port := range collectorService(watched).Spec.Ports {
		if port.Port == collectorTelemetryPort {
			t.Error("the Service serves the counters")
		}
	}
	managed := managedObservability(testKubeNeuron())
	if got := fmt.Sprint(metrics(managed)); got != "map[level:none]" {
		t.Errorf("telemetry with a Managed store = %s", got)
	}
	policy, err = collectorNetworkPolicy(managed, "operator-ns", nil)
	if err != nil || len(policy.Spec.Ingress) != 1 {
		t.Errorf("ingress with a Managed store = %+v, %v", policy.Spec.Ingress, err)
	}
	if ports := collectorDeployment(managed, "image", "digest").Spec.Template.Spec.Containers[0].Ports; len(ports) != 2 {
		t.Errorf("ports with a Managed store = %+v", ports)
	}
}
