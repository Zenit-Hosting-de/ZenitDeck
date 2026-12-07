package nodes

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// Drain errors.
var (
	// ErrDrainTimeout: not all pods were gone within the timeout. The node
	// stays cordoned.
	ErrDrainTimeout = errors.New("drain timed out")
	// ErrDrainBlocked: pods with emptyDir data or without controller need an
	// explicit flag; nothing was evicted.
	ErrDrainBlocked = errors.New("drain refused")
	// ErrNodeNotFound: the node does not exist.
	ErrNodeNotFound = errors.New("node not found")
)

// DrainOptions control a drain.
type DrainOptions struct {
	// DeleteEmptyDirData allows evicting pods with emptyDir volumes.
	DeleteEmptyDirData bool `json:"delete_emptydir_data,omitempty"`
	// Force allows evicting pods without controller.
	Force bool `json:"force,omitempty"`
	// GracePeriodSeconds for the evicted pods; <0 = the pods' own.
	GracePeriodSeconds int `json:"grace_period_seconds"`
	// Timeout of the whole drain (0 = Config.DrainTimeout).
	Timeout time.Duration `json:"timeout,omitempty"`
}

// Progress receives drain progress (*jobs.Job implements it).
type Progress interface {
	Progress(msg string, percent int)
	Log(msg string)
}

// nopProgress discards progress.
type nopProgress struct{}

func (nopProgress) Progress(string, int) {}
func (nopProgress) Log(string)           {}

// DrainResult is the outcome of a drain (job result).
type DrainResult struct {
	Node             string   `json:"node"`
	Evicted          []string `json:"evicted"`
	SkippedDaemonSet []string `json:"skipped_daemonset,omitempty"`
	SkippedMirror    []string `json:"skipped_mirror,omitempty"`
	// Remaining pods when the drain failed or timed out.
	Remaining []string `json:"remaining,omitempty"`
	// Blocked pods (emptyDir, unmanaged) when the drain was refused.
	Blocked []string `json:"blocked,omitempty"`
}

// Drainer cordons a node and evicts its pods through the eviction API
// (policy/v1): PodDisruptionBudgets are enforced by the API server (HTTP 429
// is retried until the timeout), DaemonSet pods and static pod mirrors are
// ignored, finished pods are removed, pods with emptyDir volumes or without
// controller need DeleteEmptyDirData / Force (otherwise the drain is refused
// before anything is evicted, like kubectl drain).
type Drainer struct {
	Cfg Config
	// now and sleep are replaced by tests.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

// NewDrainer returns a drainer.
func NewDrainer(cfg Config) *Drainer {
	return &Drainer{Cfg: cfg, now: time.Now, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func podKey(p *corev1.Pod) string { return p.Namespace + "/" + p.Name }

// SetUnschedulable cordons (true) or uncordons (false) a node with a merge
// patch and returns the node.
func SetUnschedulable(ctx context.Context, cs kubernetes.Interface, node string, v bool) (*corev1.Node, error) {
	patch := []byte(fmt.Sprintf(`{"spec":{"unschedulable":%t}}`, v))
	if !v {
		// null removes the field (the API server's default is false).
		patch = []byte(`{"spec":{"unschedulable":null}}`)
	}
	n, err := cs.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType, patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return nil, ErrNodeNotFound
	}
	return n, err
}

// NodePods lists the pods scheduled on a node.
func NodePods(ctx context.Context, cs kubernetes.Interface, node string, limit int) ([]corev1.Pod, error) {
	l, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node, Limit: int64(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]corev1.Pod, 0, len(l.Items))
	for _, p := range l.Items {
		// The field selector is applied by the API server; check again (and
		// for fakes that ignore field selectors).
		if p.Spec.NodeName == node {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return podKey(&out[i]) < podKey(&out[j]) })
	return out, nil
}

func finished(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

type drainPod struct {
	pod         corev1.Pod
	requested   bool
	lastAttempt time.Time
	blockedLogs int
	done        bool
}

// Drain cordons node and evicts its pods (see Drainer). progress may be nil.
func (d *Drainer) Drain(ctx context.Context, cs kubernetes.Interface, node string, o DrainOptions, progress Progress) (DrainResult, error) {
	if progress == nil {
		progress = nopProgress{}
	}
	res := DrainResult{Node: node, Evicted: []string{}}
	if err := ValidateNodeName(node); err != nil {
		return res, err
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = d.Cfg.DrainTimeout.Duration
	}
	timeout = min(timeout, d.Cfg.MaxDrainTimeout.Duration)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	progress.Progress("cordon "+node, 0)
	if _, err := SetUnschedulable(ctx, cs, node, true); err != nil {
		return res, fmt.Errorf("cordon: %w", err)
	}
	pods, err := NodePods(ctx, cs, node, d.Cfg.MaxPods)
	if err != nil {
		return res, fmt.Errorf("list pods: %w", err)
	}

	var todo []*drainPod
	var emptyDir, unmanaged []string
	for _, p := range pods {
		key := podKey(&p)
		switch {
		case IsMirror(&p):
			res.SkippedMirror = append(res.SkippedMirror, key)
			continue
		case finished(&p):
			// Completed pods can always be removed.
		default:
			if c := ControllerOf(&p); c != nil && c.Kind == "DaemonSet" {
				res.SkippedDaemonSet = append(res.SkippedDaemonSet, key)
				continue
			} else if c == nil && !o.Force {
				unmanaged = append(unmanaged, key)
			}
			if UsesEmptyDir(&p) && !o.DeleteEmptyDirData {
				emptyDir = append(emptyDir, key)
			}
		}
		todo = append(todo, &drainPod{pod: p})
	}
	for _, k := range res.SkippedDaemonSet {
		progress.Log("ignored DaemonSet pod " + k)
	}
	if len(emptyDir)+len(unmanaged) > 0 {
		var why []string
		if len(emptyDir) > 0 {
			why = append(why, fmt.Sprintf("pods with emptyDir data (delete_emptydir_data required): %s", strings.Join(emptyDir, ", ")))
		}
		if len(unmanaged) > 0 {
			why = append(why, fmt.Sprintf("pods without controller (force required): %s", strings.Join(unmanaged, ", ")))
		}
		res.Blocked = append(append(res.Blocked, emptyDir...), unmanaged...)
		msg := strings.Join(why, "; ")
		progress.Log("drain refused, node stays cordoned: " + msg)
		return res, fmt.Errorf("%w: %s", ErrDrainBlocked, msg)
	}
	total := len(todo)
	if total == 0 {
		progress.Progress("no pods to evict", 100)
		return res, nil
	}
	progress.Progress(fmt.Sprintf("evicting %d pod(s)", total), 0)

	var grace *int64
	if o.GracePeriodSeconds >= 0 {
		g := int64(o.GracePeriodSeconds)
		grace = &g
	}
	doneCount := 0
	for {
		for _, p := range todo {
			if p.done || p.requested {
				continue
			}
			if !p.lastAttempt.IsZero() && d.now().Sub(p.lastAttempt) < d.Cfg.EvictionRetryInterval.Duration {
				continue
			}
			p.lastAttempt = d.now()
			key := podKey(&p.pod)
			err := evict(ctx, cs, &p.pod, grace)
			switch {
			case err == nil:
				p.requested = true
				progress.Log("evicting " + key)
			case apierrors.IsNotFound(err):
				p.requested = true
			case apierrors.IsTooManyRequests(err):
				// Refused by a PodDisruptionBudget: retry later.
				if p.blockedLogs < 3 {
					progress.Log("eviction of " + key + " blocked by a PodDisruptionBudget, retrying")
				}
				p.blockedLogs++
			case ctx.Err() != nil:
				return d.timedOut(res, todo, progress)
			default:
				res.Remaining = remaining(todo)
				return res, fmt.Errorf("evict %s: %w", key, err)
			}
		}
		for _, p := range todo {
			if p.done || !p.requested {
				continue
			}
			gone, err := podGone(ctx, cs, &p.pod)
			if err != nil {
				if ctx.Err() != nil {
					return d.timedOut(res, todo, progress)
				}
				continue // transient; checked again
			}
			if gone {
				p.done = true
				doneCount++
				res.Evicted = append(res.Evicted, podKey(&p.pod))
				progress.Progress(fmt.Sprintf("evicted %s (%d/%d)", podKey(&p.pod), doneCount, total), doneCount*100/total)
			}
		}
		if doneCount == total {
			progress.Progress(fmt.Sprintf("node %s drained", node), 100)
			return res, nil
		}
		if err := d.sleep(ctx, d.Cfg.PollInterval.Duration); err != nil {
			return d.timedOut(res, todo, progress)
		}
	}
}

func (d *Drainer) timedOut(res DrainResult, todo []*drainPod, progress Progress) (DrainResult, error) {
	res.Remaining = remaining(todo)
	progress.Log("drain timed out, node stays cordoned; remaining: " + strings.Join(res.Remaining, ", "))
	return res, fmt.Errorf("%w: %d pod(s) remaining", ErrDrainTimeout, len(res.Remaining))
}

func remaining(todo []*drainPod) []string {
	var out []string
	for _, p := range todo {
		if !p.done {
			out = append(out, podKey(&p.pod))
		}
	}
	return out
}

func evict(ctx context.Context, cs kubernetes.Interface, p *corev1.Pod, grace *int64) error {
	ev := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace},
		DeleteOptions: &metav1.DeleteOptions{
			GracePeriodSeconds: grace,
			// Only evict the pod we looked at (not a recreated one of the same name).
			Preconditions: &metav1.Preconditions{UID: &p.UID},
		},
	}
	return cs.PolicyV1().Evictions(p.Namespace).Evict(ctx, ev)
}

// podGone reports whether the pod was deleted (or replaced by a new pod of
// the same name).
func podGone(ctx context.Context, cs kubernetes.Interface, p *corev1.Pod) (bool, error) {
	cur, err := cs.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return cur.UID != p.UID, nil
}
