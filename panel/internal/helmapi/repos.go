package helmapi

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func (s *Service) repoProto(r sqlc.ListHelmRepositoriesRow) *apiv1.HelmRepository {
	return &apiv1.HelmRepository{
		Id: r.ID.String(), Name: r.Name, Url: r.Url, Oci: r.Oci,
		HasCredentials: len(r.CredentialsEnc) > 0,
		Username:       s.d.Helm.Username(sqlc.HelmRepository{ID: r.ID, Name: r.Name, Url: r.Url, CredentialsEnc: r.CredentialsEnc, Oci: r.Oci}),
		CreatedAt:      ts(r.CreatedAt), UpdatedAt: ts(r.UpdatedAt),
		ChartCount: uint32(max(r.IndexChartCount, 0)), VersionCount: uint32(max(r.IndexVersionCount, 0)), //nolint:gosec // non-negative
		IndexFetchedAt: tsp(r.IndexFetchedAt), IndexLastAttemptAt: tsp(r.IndexLastAttemptAt), IndexError: r.IndexLastError,
	}
}

func rowFromRepo(r sqlc.HelmRepository) sqlc.ListHelmRepositoriesRow {
	return sqlc.ListHelmRepositoriesRow{ID: r.ID, Name: r.Name, Url: r.Url, CredentialsEnc: r.CredentialsEnc, Oci: r.Oci,
		CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

// repoRow returns the list row (with index state) of one repository.
func (s *Service) repoRow(ctx context.Context, r helm.Repository) sqlc.ListHelmRepositoriesRow {
	rows, err := sqlc.New(s.d.Pool).ListHelmRepositories(ctx)
	if err == nil {
		for _, x := range rows {
			if x.ID == r.ID {
				return x
			}
		}
	}
	return rowFromRepo(r.Row)
}

func credsFromProto(c *apiv1.HelmCredentials) *helm.Credentials {
	if c == nil {
		return nil
	}
	return &helm.Credentials{Username: c.GetUsername(), Password: c.GetPassword()}
}

// ListRepositories implements HelmServiceHandler.
func (s *Service) ListRepositories(ctx context.Context, _ *connect.Request[apiv1.ListHelmRepositoriesRequest]) (*connect.Response[apiv1.ListHelmRepositoriesResponse], error) {
	rows, err := sqlc.New(s.d.Pool).ListHelmRepositories(ctx)
	if err != nil {
		return nil, s.toConnect("list helm repositories", err)
	}
	cfg := s.d.Helm.Config()
	out := &apiv1.ListHelmRepositoriesResponse{OciEnabled: cfg.AllowOCI, HttpAllowed: cfg.AllowHTTP}
	for _, r := range rows {
		out.Repositories = append(out.Repositories, s.repoProto(r))
	}
	return connect.NewResponse(out), nil
}

// AddRepository implements HelmServiceHandler.
func (s *Service) AddRepository(ctx context.Context, req *connect.Request[apiv1.AddHelmRepositoryRequest]) (*connect.Response[apiv1.AddHelmRepositoryResponse], error) {
	m := req.Msg
	name := strings.TrimSpace(m.GetName())
	entry := actorEntry(ctx, ActionRepoAdd, helm.TargetRepository, "")
	entry.Details["name"], entry.Details["url"], entry.Details["oci"] = name, m.GetUrl(), m.GetOci()
	entry.Details["has_credentials"] = m.GetCredentials() != nil
	var repo helm.Repository
	var jobID string
	err := s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		var err error
		repo, err = s.d.Helm.AddRepository(ctx, q, helm.AddRepositoryRequest{Name: name, URL: m.GetUrl(), OCI: m.GetOci(),
			Credentials: credsFromProto(m.GetCredentials()), CreatedBy: principal(ctx).UserID})
		if err != nil {
			return err
		}
		e := entry
		e.TargetID, e.Details["url"] = repo.ID.String(), repo.URL
		if !repo.OCI {
			rec, err := s.d.Helm.EnqueueRefresh(ctx, tx, s.d.Jobs, repo.ID, s.jobOpts(ctx))
			if err != nil {
				return err
			}
			jobID = rec.ID.String()
			e.Details["job_id"] = jobID
		}
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		return nil, s.fail(ctx, entry, s.toConnect("add helm repository", err))
	}
	return connect.NewResponse(&apiv1.AddHelmRepositoryResponse{Repository: s.repoProto(rowFromRepo(repo.Row)), JobId: jobID}), nil
}

func (s *Service) jobOpts(ctx context.Context) jobs.EnqueueOptions {
	p := principal(ctx)
	return jobs.EnqueueOptions{CreatedBy: p.Username, CreatedByID: p.UserID}
}

// UpdateRepository implements HelmServiceHandler.
func (s *Service) UpdateRepository(ctx context.Context, req *connect.Request[apiv1.UpdateHelmRepositoryRequest]) (*connect.Response[apiv1.UpdateHelmRepositoryResponse], error) {
	m := req.Msg
	entry := actorEntry(ctx, ActionRepoUpdate, helm.TargetRepository, m.GetId())
	id, err := parseID(m.GetId(), "repository id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	entry.Details["credentials_replaced"], entry.Details["credentials_cleared"] = m.GetCredentials() != nil, m.GetClearCredentials()
	var res helm.UpdateResult
	var jobID string
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		var err error
		res, err = s.d.Helm.UpdateRepository(ctx, q, helm.UpdateRepositoryRequest{ID: id, Name: strings.TrimSpace(m.GetName()),
			URL: m.GetUrl(), Credentials: credsFromProto(m.GetCredentials()), ClearCredentials: m.GetClearCredentials()})
		if err != nil {
			return err
		}
		e := entry
		e.Details["name"], e.Details["url"] = res.Repository.Name, res.Repository.URL
		if res.Before.Name != res.Repository.Name {
			e.Details["old_name"] = res.Before.Name
		}
		if res.URLChanged {
			e.Details["old_url"] = res.Before.URL
		}
		e.Details["credentials_dropped"] = res.CredentialsDropped
		if res.URLChanged && !res.Repository.OCI {
			rec, err := s.d.Helm.EnqueueRefresh(ctx, tx, s.d.Jobs, id, s.jobOpts(ctx))
			var dup *jobs.DuplicateError
			switch {
			case errors.As(err, &dup):
				jobID = dup.ExistingID.String()
			case err != nil:
				return err
			default:
				jobID = rec.ID.String()
			}
			e.Details["job_id"] = jobID
		}
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if errors.Is(err, helm.ErrNotFound) {
		err = connect.NewError(connect.CodeNotFound, errors.New("repository not found"))
	}
	if err != nil {
		return nil, s.fail(ctx, entry, s.toConnect("update helm repository", err))
	}
	return connect.NewResponse(&apiv1.UpdateHelmRepositoryResponse{Repository: s.repoProto(s.repoRow(ctx, res.Repository)),
		CredentialsDropped: res.CredentialsDropped, JobId: jobID}), nil
}

// DeleteRepository implements HelmServiceHandler.
func (s *Service) DeleteRepository(ctx context.Context, req *connect.Request[apiv1.DeleteHelmRepositoryRequest]) (*connect.Response[apiv1.DeleteHelmRepositoryResponse], error) {
	entry := actorEntry(ctx, ActionRepoDelete, helm.TargetRepository, req.Msg.GetId())
	id, err := parseID(req.Msg.GetId(), "repository id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		r, err := s.d.Helm.DeleteRepository(ctx, q, id, req.Msg.GetConfirmName())
		if err != nil {
			return err
		}
		e := entry
		e.Details["name"], e.Details["url"] = r.Name, r.URL
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	switch {
	case errors.Is(err, helm.ErrNotFound):
		err = connect.NewError(connect.CodeNotFound, errors.New("repository not found"))
	case errors.Is(err, helm.ErrConfirm):
		err = invalid("confirm_name does not match the repository name")
	}
	if err != nil {
		return nil, s.fail(ctx, entry, s.toConnect("delete helm repository", err))
	}
	return connect.NewResponse(&apiv1.DeleteHelmRepositoryResponse{}), nil
}

// RefreshRepository implements HelmServiceHandler.
func (s *Service) RefreshRepository(ctx context.Context, req *connect.Request[apiv1.RefreshHelmRepositoryRequest]) (*connect.Response[apiv1.RefreshHelmRepositoryResponse], error) {
	entry := actorEntry(ctx, ActionRepoRefresh, helm.TargetRepository, req.Msg.GetId())
	id, err := parseID(req.Msg.GetId(), "repository id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	var jobID string
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		r, err := q.GetHelmRepository(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodeNotFound, errors.New("repository not found"))
		} else if err != nil {
			return err
		}
		if r.Oci {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("OCI registries have no index"))
		}
		rec, err := s.d.Helm.EnqueueRefresh(ctx, tx, s.d.Jobs, id, s.jobOpts(ctx))
		var dup *jobs.DuplicateError
		if errors.As(err, &dup) {
			jobID = dup.ExistingID.String()
			return nil // already running: nothing changed, nothing to audit
		} else if err != nil {
			return err
		}
		jobID = rec.ID.String()
		e := entry
		e.Details["name"], e.Details["job_id"] = r.Name, jobID
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		return nil, s.fail(ctx, entry, s.toConnect("refresh helm repository", err))
	}
	return connect.NewResponse(&apiv1.RefreshHelmRepositoryResponse{JobId: jobID}), nil
}
