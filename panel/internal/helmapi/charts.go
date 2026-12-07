package helmapi

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"helm.sh/helm/v3/pkg/chart"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func summaryProto(repoID uuid.UUID, repoName string, v helm.ChartVersion) *apiv1.HelmChartSummary {
	return &apiv1.HelmChartSummary{
		RepositoryId: repoID.String(), RepositoryName: repoName, Name: v.Name, Version: v.Version, AppVersion: v.AppVersion,
		Description: v.Description, IconUrl: v.Icon, Deprecated: v.Deprecated, Keywords: v.Keywords,
	}
}

// SearchCharts implements HelmServiceHandler.
func (s *Service) SearchCharts(ctx context.Context, req *connect.Request[apiv1.SearchHelmChartsRequest]) (*connect.Response[apiv1.SearchHelmChartsResponse], error) {
	m := req.Msg
	if len(m.GetQuery()) > maxQueryLen {
		return nil, invalid("query is too long")
	}
	repoID := uuid.Nil
	if m.GetRepositoryId() != "" {
		var err error
		if repoID, err = parseID(m.GetRepositoryId(), "repository_id"); err != nil {
			return nil, err
		}
	}
	limit := int(m.GetLimit())
	if limit == 0 {
		limit = defaultSearchLimit
	}
	if limit < 1 || limit > maxSearchLimit {
		return nil, invalid("limit must be between 1 and 500")
	}
	res, truncated, err := s.d.Helm.Search(ctx, m.GetQuery(), repoID, m.GetIncludeDeprecated(), limit)
	if err != nil {
		return nil, s.toConnect("search charts", err)
	}
	out := &apiv1.SearchHelmChartsResponse{Truncated: truncated}
	for _, r := range res {
		out.Charts = append(out.Charts, summaryProto(r.RepositoryID, r.RepositoryName, r.Latest))
	}
	return connect.NewResponse(out), nil
}

func chartRef(r *apiv1.HelmChartRef) (helm.ChartRef, error) {
	if r == nil {
		return helm.ChartRef{}, invalid("chart is required")
	}
	id, err := parseID(r.GetRepositoryId(), "repository_id")
	if err != nil {
		return helm.ChartRef{}, err
	}
	ref := helm.ChartRef{RepositoryID: id, Chart: r.GetChart(), Version: strings.TrimSpace(r.GetVersion())}
	if err := ref.Validate(); err != nil {
		return helm.ChartRef{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return ref, nil
}

func (s *Service) loadChart(ctx context.Context, ref helm.ChartRef) (*helm.LoadedChart, error) {
	lc, err := s.d.Helm.LoadChart(ctx, ref)
	if errors.Is(err, helm.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New(cleanMsg(err)))
	}
	if err != nil {
		return nil, s.toConnect("load chart", err)
	}
	return lc, nil
}

// GetChart implements HelmServiceHandler.
func (s *Service) GetChart(ctx context.Context, req *connect.Request[apiv1.GetHelmChartRequest]) (*connect.Response[apiv1.GetHelmChartResponse], error) {
	m := req.Msg
	ref, err := chartRef(&apiv1.HelmChartRef{RepositoryId: m.GetRepositoryId(), Chart: m.GetChart(), Version: m.GetVersion()})
	if err != nil {
		return nil, err
	}
	d, err := s.d.Helm.ChartDetails(ctx, ref)
	if errors.Is(err, helm.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New(cleanMsg(err)))
	}
	if err != nil {
		return nil, s.toConnect("get chart", err)
	}
	md := d.Chart.Metadata
	out := &apiv1.GetHelmChartResponse{
		Chart: &apiv1.HelmChartSummary{RepositoryId: d.RepositoryID.String(), RepositoryName: d.Repository, Name: d.Name,
			Version: d.Version, AppVersion: md.AppVersion, Description: md.Description, IconUrl: httpsURL(md.Icon),
			Deprecated: d.Deprecated, Keywords: md.Keywords},
		Version: d.Version, AppVersion: md.AppVersion, KubeVersion: md.KubeVersion, Home: httpsURL(md.Home),
		Type: chartType(md), ValuesYaml: d.ValuesYAML, ValuesTruncated: d.ValuesTruncated,
		Readme: d.Readme, ReadmeTruncated: d.ReadmeTruncated, Digest: d.Digest,
	}
	for _, src := range md.Sources {
		if u := httpsURL(src); u != "" {
			out.Sources = append(out.Sources, u)
		}
	}
	for _, mt := range md.Maintainers {
		if mt != nil {
			out.Maintainers = append(out.Maintainers, &apiv1.HelmChartMaintainer{Name: mt.Name, Email: mt.Email, Url: httpsURL(mt.URL)})
		}
	}
	for _, dep := range md.Dependencies {
		if dep != nil {
			out.Dependencies = append(out.Dependencies, dep.Name+"@"+dep.Version)
		}
	}
	for _, v := range d.Versions {
		out.Versions = append(out.Versions, &apiv1.HelmChartVersion{Version: v.Version, AppVersion: v.AppVersion,
			CreatedAt: ts(v.Created), Deprecated: v.Deprecated, KubeVersion: v.KubeVersion})
	}
	return connect.NewResponse(out), nil
}

func chartType(md *chart.Metadata) string {
	if md.Type == "" {
		return "application"
	}
	return md.Type
}

// httpsURL passes only https URLs (chart metadata is untrusted and shown as
// links).
func httpsURL(u string) string {
	if len(u) > 2048 || !strings.HasPrefix(strings.ToLower(u), "https://") {
		return ""
	}
	return u
}
