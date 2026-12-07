package containers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Deployment states (compose_deployments.state).
const (
	StatePending   = "pending"
	StateDeploying = "deploying"
	StateDeployed  = "deployed"
	StateFailed    = "failed"
	StateStopping  = "stopping"
	StateStopped   = "stopped"
)

// Registrar registers job kinds (*jobs.Engine).
type Registrar interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
}

var _ Registrar = (*jobs.Engine)(nil)

// Runner executes the container job kinds.
type Runner struct {
	lib     *Library
	svc     *Service
	servers ServerLister
	log     *slog.Logger
}

// ServerLister lists server ids for the image update check (all servers
// when the job names none).
type ServerLister interface {
	ServerIDs(ctx context.Context) ([]uuid.UUID, error)
}

// PGServerLister lists servers from the database.
type PGServerLister struct{ DB sqlc.DBTX }

// ServerIDs implements ServerLister.
func (p PGServerLister) ServerIDs(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := p.DB.Query(ctx, `SELECT id FROM servers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// NewRunner returns the job runner.
func NewRunner(lib *Library, svc *Service, servers ServerLister, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{lib: lib, svc: svc, servers: servers, log: log}
}

// RegisterJobs registers JobComposeDeploy and JobImageUpdateCheck.
func (r *Runner) RegisterJobs(reg Registrar) error {
	cfg := r.svc.Config()
	if err := reg.Register(JobComposeDeploy, r.Deploy, jobs.KindOptions{
		MaxAttempts: 1, Timeout: cfg.ComposeTimeout.Duration + cfg.ActionTimeout.Duration, OnLeaseExpiry: jobs.LeaseFail,
	}); err != nil {
		return err
	}
	return reg.Register(JobImageUpdateCheck, r.ImageUpdateCheck, jobs.KindOptions{
		MaxAttempts: 1, Timeout: cfg.ImageUpdateCheck.Timeout.Duration, OnLeaseExpiry: jobs.LeaseRequeue,
	})
}

// DeployResult is the stored result of JobComposeDeploy.
type DeployResult struct {
	Stack   string `json:"stack"`
	Version int32  `json:"version"`
	Output  string `json:"output"`
}

// Deploy is the JobComposeDeploy handler.
func (r *Runner) Deploy(ctx context.Context, j *jobs.Job) (any, error) {
	var p DeployPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	fail := func(err error) (any, error) {
		// Use a fresh context: ctx may be canceled.
		if _, serr := r.lib.SetState(context.WithoutCancel(ctx), p.StackID, p.ServerID, StateFailed, err.Error()); serr != nil {
			r.log.Error("compose deploy: store state", "stack", p.StackID, "server", p.ServerID, "err", serr)
		}
		return nil, err
	}
	st, err := r.lib.Get(ctx, p.StackID)
	if err != nil {
		return fail(err)
	}
	if st.Version != p.Version {
		return fail(fmt.Errorf("%w: stack %s changed since the deploy was requested (version %d, now %d); deploy again",
			ErrConflict, st.Name, p.Version, st.Version))
	}
	env, err := r.lib.Environment(st)
	if err != nil {
		return fail(err)
	}
	if _, err := r.lib.SetState(ctx, p.StackID, p.ServerID, StateDeploying, ""); err != nil {
		return fail(err)
	}
	j.Progress(fmt.Sprintf("compose up %s (version %d)", st.Name, st.Version), 10)
	out, err := r.svc.ComposeUp(ctx, Call{ServerID: p.ServerID, RequestedBy: j.CreatedBy, AuditID: "job:" + j.ID.String()},
		st.Name, st.ComposeYaml, env, p.Pull)
	if out != "" {
		j.Log(truncate(out, 4000))
	}
	if err != nil {
		return fail(err)
	}
	if _, err := r.lib.SetState(ctx, p.StackID, p.ServerID, StateDeployed, ""); err != nil {
		return nil, err
	}
	j.Progress("deployed", 100)
	return DeployResult{Stack: st.Name, Version: st.Version, Output: truncate(out, 8000)}, nil
}

// Stop runs "compose down" for a stack on one server synchronously.
func (r *Runner) Stop(ctx context.Context, c Call, stackID uuid.UUID, removeVolumes bool) (sqlc.ComposeDeployment, string, error) {
	st, err := r.lib.Get(ctx, stackID)
	if err != nil {
		return sqlc.ComposeDeployment{}, "", err
	}
	if _, err := r.lib.SetState(ctx, stackID, c.ServerID, StateStopping, ""); err != nil {
		return sqlc.ComposeDeployment{}, "", err
	}
	out, err := r.svc.ComposeDown(ctx, c, st.Name, removeVolumes)
	state, msg := StateStopped, ""
	if err != nil {
		state, msg = StateFailed, err.Error()
	}
	d, serr := r.lib.SetState(context.WithoutCancel(ctx), stackID, c.ServerID, state, msg)
	if err != nil {
		return d, out, err
	}
	return d, out, serr
}

// ImageCheckPayload is the payload of JobImageUpdateCheck.
type ImageCheckPayload struct {
	ServerIDs []uuid.UUID `json:"server_ids,omitempty"`
}

// ImageUpdate is one checked image of a running container.
type ImageUpdate struct {
	ServerID        uuid.UUID `json:"server_id"`
	Containers      []string  `json:"containers"`
	Image           string    `json:"image"`
	LocalDigests    []string  `json:"local_digests,omitempty"`
	RemoteDigest    string    `json:"remote_digest,omitempty"`
	UpdateAvailable bool      `json:"update_available"`
	Error           string    `json:"error,omitempty"`
}

// ImageCheckResult is the stored result of JobImageUpdateCheck.
type ImageCheckResult struct {
	Images []ImageUpdate `json:"images"`
	// Skipped servers with the reason (offline, no runtime, unsupported).
	Skipped map[string]string `json:"skipped,omitempty"`
}

// ImageUpdateCheck is the JobImageUpdateCheck handler: for every running
// container it compares the repo digests of the local image with the digest
// the registry reports for the container's image reference. Images pinned by
// digest and images without a repo digest (built locally) are skipped.
func (r *Runner) ImageUpdateCheck(ctx context.Context, j *jobs.Job) (any, error) {
	var p ImageCheckPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	servers := p.ServerIDs
	if len(servers) == 0 {
		var err error
		if servers, err = r.servers.ServerIDs(ctx); err != nil {
			return nil, err
		}
	}
	res := ImageCheckResult{Images: []ImageUpdate{}, Skipped: map[string]string{}}
	for i, sid := range servers {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		j.Progress(fmt.Sprintf("server %d/%d", i+1, len(servers)), i*100/len(servers))
		ups, reason := r.checkServer(ctx, sid)
		if reason != "" {
			res.Skipped[sid.String()] = reason
		}
		res.Images = append(res.Images, ups...)
	}
	n := 0
	for _, u := range res.Images {
		if u.UpdateAvailable {
			n++
		}
	}
	j.Progress(fmt.Sprintf("%d images checked, %d updates available", len(res.Images), n), 100)
	return res, nil
}

func (r *Runner) checkServer(ctx context.Context, sid uuid.UUID) ([]ImageUpdate, string) {
	if !r.svc.IsConnected(sid) {
		return nil, "agent not connected"
	}
	c := Call{ServerID: sid, RequestedBy: "system"}
	rt, err := r.svc.Runtime(ctx, c)
	switch {
	case err != nil:
		return nil, truncate(err.Error(), 300)
	case rt.Kind == "":
		return nil, "no container runtime"
	}
	ctrs, err := r.svc.ListContainers(ctx, c, false)
	if err != nil {
		return nil, truncate(err.Error(), 300)
	}
	imgs, err := r.svc.ListImages(ctx, c)
	if err != nil {
		return nil, truncate(err.Error(), 300)
	}
	byID := map[string]Image{}
	for _, im := range imgs {
		byID[im.ID] = im
	}
	type entry struct {
		u   ImageUpdate
		img Image
	}
	refs := map[string]*entry{}
	var order []string
	for _, ct := range ctrs {
		if ct.State != "" && ct.State != "running" {
			continue
		}
		ref := ct.Image
		if strings.Contains(ref, "@sha256:") || ValidateImageRef(ref) != nil {
			continue // pinned by digest or an image id
		}
		e, ok := refs[ref]
		if !ok {
			e = &entry{u: ImageUpdate{ServerID: sid, Image: ref}, img: byID[ct.ImageID]}
			refs[ref] = e
			order = append(order, ref)
		}
		e.u.Containers = append(e.u.Containers, ct.Name)
	}
	limit := r.svc.Config().ImageUpdateCheck.MaxImagesPerServer
	var out []ImageUpdate
	for i, ref := range order {
		e := refs[ref]
		if i >= limit {
			e.u.Error = "skipped: max_images_per_server reached"
			out = append(out, e.u)
			continue
		}
		e.u.LocalDigests = digestsOf(e.img.RepoDigests)
		if len(e.u.LocalDigests) == 0 {
			e.u.Error = "local image has no registry digest"
			out = append(out, e.u)
			continue
		}
		d, err := r.svc.RegistryDigest(ctx, c, ref)
		switch {
		case errors.Is(err, ErrUnsupported):
			return out, "registry digest lookup not supported by the agent"
		case err != nil:
			e.u.Error = truncate(err.Error(), 300)
		default:
			e.u.RemoteDigest = d
			e.u.UpdateAvailable = d != "" && !slices.Contains(e.u.LocalDigests, d)
		}
		out = append(out, e.u)
	}
	return out, ""
}

// digestsOf extracts "sha256:..." from "repo@sha256:..." entries.
func digestsOf(repoDigests []string) []string {
	var out []string
	for _, rd := range repoDigests {
		if _, d, ok := strings.Cut(rd, "@"); ok && strings.HasPrefix(d, "sha256:") {
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
