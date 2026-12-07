package containers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ListImages lists images.
func (s *Service) ListImages(ctx context.Context, all bool) (*agentv1.ImageList, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	q := url.Values{}
	if all {
		q.Set("all", "1")
	}
	var raw []struct {
		ID          string   `json:"Id"`
		RepoTags    []string `json:"RepoTags"`
		RepoDigests []string `json:"RepoDigests"`
		Size        int64    `json:"Size"`
		Created     int64    `json:"Created"`
		Containers  int64    `json:"Containers"`
	}
	if err := s.engine.getJSON(ctx, "/images/json", q, &raw); err != nil {
		return nil, err
	}
	out := &agentv1.ImageList{}
	for i, im := range raw {
		if i >= s.cfg.MaxListItems {
			break
		}
		tags := make([]string, 0, len(im.RepoTags))
		for _, t := range im.RepoTags {
			if t != "<none>:<none>" {
				tags = append(tags, t)
			}
		}
		img := &agentv1.Image{Id: im.ID, RepoTags: tags, RepoDigests: im.RepoDigests, SizeBytes: im.Size, Containers: im.Containers, Dangling: len(tags) == 0}
		if im.Created > 0 {
			img.Created = timestamppb.New(time.Unix(im.Created, 0))
		}
		out.Images = append(out.Images, img)
	}
	return out, nil
}

// PullImage pulls ref. progress (may be nil) receives status lines.
func (s *Service) PullImage(ctx context.Context, p *agentv1.PullImage, progress func(string)) (*agentv1.ImageOperationResult, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.PullTimeoutSeconds)*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("fromImage", p.GetRef())
	if p.GetPlatform() != "" {
		q.Set("platform", p.GetPlatform())
	}
	body, _, err := s.engine.stream(ctx, "POST", "/images/create", q)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	res := &agentv1.ImageOperationResult{Ref: p.GetRef()}
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var last time.Time
	for sc.Scan() {
		var m struct {
			Status      string `json:"status"`
			ID          string `json:"id"`
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Error != "" || m.ErrorDetail.Message != "" {
			msg := m.ErrorDetail.Message
			if msg == "" {
				msg = m.Error
			}
			return nil, fmt.Errorf("pull %s: %s", p.GetRef(), truncate(msg, 512))
		}
		if d, ok := strings.CutPrefix(m.Status, "Digest: "); ok {
			res.Digest = d
		}
		if m.Status != "" && m.ID == "" {
			res.Status = truncate(m.Status, 512)
		}
		if progress != nil && m.Status != "" && time.Since(last) > time.Second {
			last = time.Now()
			progress(truncate(strings.TrimSpace(m.ID+" "+m.Status), 256))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("pull %s: %w", p.GetRef(), err)
	}
	return res, nil
}

type deleteItem struct {
	Untagged string `json:"Untagged"`
	Deleted  string `json:"Deleted"`
}

// RemoveImage removes an image (refused while protected containers use it).
func (s *Service) RemoveImage(ctx context.Context, r *agentv1.RemoveImage) (*agentv1.ImageOperationResult, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	if r.GetForce() {
		// A forced removal untags images in use; keep protected containers'
		// images intact.
		raw, err := s.listRaw(ctx, true, map[string][]string{"ancestor": {r.GetRef()}})
		if err != nil && !IsNotFound(err) {
			return nil, err
		}
		for _, c := range raw {
			if s.toContainer(c).Protected {
				return nil, fmt.Errorf("image %s is used by a protected container: %w", r.GetRef(), ErrProtected)
			}
		}
	}
	q := url.Values{}
	if r.GetForce() {
		q.Set("force", "1")
	}
	var items []deleteItem
	if err := s.engine.callJSON(ctx, "DELETE", "/images/"+r.GetRef(), q, nil, &items); err != nil {
		return nil, err
	}
	res := &agentv1.ImageOperationResult{Ref: r.GetRef()}
	addDeleted(res, items)
	return res, nil
}

// PruneImages removes unused images.
func (s *Service) PruneImages(ctx context.Context, danglingOnly bool) (*agentv1.ImageOperationResult, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.PullTimeoutSeconds)*time.Second)
	defer cancel()
	f := map[string][]string{"dangling": {"true"}}
	if !danglingOnly {
		f["dangling"] = []string{"false"}
	}
	b, _ := json.Marshal(f)
	q := url.Values{"filters": {string(b)}}
	var raw struct {
		ImagesDeleted  []deleteItem `json:"ImagesDeleted"`
		SpaceReclaimed uint64       `json:"SpaceReclaimed"`
	}
	if err := s.engine.callJSON(ctx, "POST", "/images/prune", q, nil, &raw); err != nil {
		return nil, err
	}
	res := &agentv1.ImageOperationResult{SpaceReclaimedBytes: raw.SpaceReclaimed}
	addDeleted(res, raw.ImagesDeleted)
	return res, nil
}

func addDeleted(res *agentv1.ImageOperationResult, items []deleteItem) {
	for _, it := range items {
		if it.Untagged != "" {
			res.Untagged = append(res.Untagged, it.Untagged)
		}
		if it.Deleted != "" {
			res.Deleted = append(res.Deleted, it.Deleted)
		}
	}
}

// --- stats ---------------------------------------------------------------------

type statsResp struct {
	Name     string `json:"name"`
	ID       string `json:"id"`
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs  uint32 `json:"online_cpus"`
	} `json:"cpu_stats"`
	PreCPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemUsage uint64 `json:"system_cpu_usage"`
	} `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
	BlkioStats struct {
		IOServiceBytesRecursive []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
	PidsStats struct {
		Current uint64 `json:"current"`
	} `json:"pids_stats"`
}

func toStats(r statsResp) *agentv1.ContainerStats {
	st := &agentv1.ContainerStats{Id: r.ID, Name: strings.TrimPrefix(r.Name, "/"), MemoryLimitBytes: r.MemoryStats.Limit, Pids: r.PidsStats.Current}
	// Memory usage as "docker stats": usage minus page cache.
	mem := r.MemoryStats.Usage
	cache := r.MemoryStats.Stats["inactive_file"]
	if cache == 0 {
		cache = r.MemoryStats.Stats["total_inactive_file"]
	}
	if cache < mem {
		mem -= cache
	}
	st.MemoryUsageBytes = mem
	cpuDelta := float64(r.CPUStats.CPUUsage.TotalUsage) - float64(r.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(r.CPUStats.SystemUsage) - float64(r.PreCPUStats.SystemUsage)
	if cpuDelta > 0 && sysDelta > 0 && r.PreCPUStats.SystemUsage > 0 {
		n := float64(r.CPUStats.OnlineCPUs)
		if n == 0 {
			n = 1
		}
		st.CpuPercent = cpuDelta / sysDelta * n * 100
	}
	for _, n := range r.Networks {
		st.NetworkRxBytes += n.RxBytes
		st.NetworkTxBytes += n.TxBytes
	}
	for _, b := range r.BlkioStats.IOServiceBytesRecursive {
		switch strings.ToLower(b.Op) {
		case "read":
			st.BlockReadBytes += b.Value
		case "write":
			st.BlockWriteBytes += b.Value
		}
	}
	return st
}

// statsParallel bounds concurrent stats requests.
const statsParallel = 8

// Stats samples the given containers (all running ones if ids is empty).
// Containers that disappear meanwhile are skipped.
func (s *Service) Stats(ctx context.Context, ids []string) (*agentv1.ContainerStatsList, error) {
	ctx, cancel := s.reqCtx(ctx)
	defer cancel()
	if len(ids) == 0 {
		raw, err := s.listRaw(ctx, false, nil)
		if err != nil {
			return nil, err
		}
		for i, c := range raw {
			if i >= MaxStatsIDs {
				break
			}
			ids = append(ids, c.ID)
		}
	}
	out := make([]*agentv1.ContainerStats, len(ids))
	errs := make([]error, len(ids))
	sem := make(chan struct{}, statsParallel)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var r statsResp
			q := url.Values{"stream": {"false"}}
			if err := s.engine.getJSON(ctx, "/containers/"+url.PathEscape(id)+"/stats", q, &r); err != nil {
				errs[i] = err
				return
			}
			out[i] = toStats(r)
		}()
	}
	wg.Wait()
	res := &agentv1.ContainerStatsList{}
	for i, st := range out {
		if st != nil {
			res.Stats = append(res.Stats, st)
		} else if !IsNotFound(errs[i]) {
			return nil, errs[i]
		}
	}
	return res, nil
}
