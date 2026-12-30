package autoscale

import (
	"context"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type jobDurationKey struct {
	repoID   int64
	workflow string
	jobName  string
	platform string
}

type jobDurationSpecKey struct {
	repoID      int64
	workflow    string
	jobName     string
	platform    string
	machineSpec string
}

type repoPlatformKey struct {
	repoID   int64
	platform string
}

type durationEstimates struct {
	bySpec         map[jobDurationSpecKey]time.Duration
	byJob          map[jobDurationKey]time.Duration
	byRepoPlatform map[repoPlatformKey]time.Duration
}

func (d durationEstimates) forJob(k jobDurationKey, machineSpec string) time.Duration {
	if machineSpec != "" {
		sk := jobDurationSpecKey{
			repoID:      k.repoID,
			workflow:    k.workflow,
			jobName:     k.jobName,
			platform:    k.platform,
			machineSpec: machineSpec,
		}
		if v := d.bySpec[sk]; v > 0 {
			return v
		}
	}
	if v := d.byJob[k]; v > 0 {
		return v
	}
	if v := d.byRepoPlatform[repoPlatformKey{repoID: k.repoID, platform: k.platform}]; v > 0 {
		return v
	}
	return defaultEstimatedJobDuration
}

func (d durationEstimates) specMapForJob(k jobDurationKey, specs []string) map[string]time.Duration {
	var out map[string]time.Duration
	for _, sp := range specs {
		if sp == "" {
			continue
		}
		sk := jobDurationSpecKey{
			repoID:      k.repoID,
			workflow:    k.workflow,
			jobName:     k.jobName,
			platform:    k.platform,
			machineSpec: sp,
		}
		if v := d.bySpec[sk]; v > 0 {
			if out == nil {
				out = make(map[string]time.Duration)
			}
			out[sp] = v
		}
	}
	return out
}

type runningJobRef struct {
	runnerID    int64
	runID       int64
	key         jobDurationKey
	machineSpec string
	startedAt   time.Time
}

func collectDurationKeys(pendingKeys map[int64]jobDurationKey, runningRefs []runningJobRef) []jobDurationKey {
	seen := make(map[jobDurationKey]struct{}, len(pendingKeys)+len(runningRefs))
	out := make([]jobDurationKey, 0, len(pendingKeys)+len(runningRefs))
	for _, k := range pendingKeys {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	for _, r := range runningRefs {
		if _, ok := seen[r.key]; !ok {
			seen[r.key] = struct{}{}
			out = append(out, r.key)
		}
	}
	return out
}

func loadRunningJobRefs(ctx context.Context, q store.Querier) ([]runningJobRef, error) {
	rows, err := q.Query(ctx, `SELECT a.runner_id, j.run_id, r.repo_id, r.workflow, j.job_name, j.platform,
		coalesce(nullif(btrim(a.machine_type), ''), nullif(btrim(t.provider_config->>'machine_type'), ''), nullif(btrim(t.name), ''), ''),
		a.started_at
		FROM jobs j
		JOIN runs r ON r.id=j.run_id
		JOIN attempts a ON a.id=j.current_attempt_id
		LEFT JOIN ci_runners c ON c.runner_id=a.runner_id
		LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
		LEFT JOIN cloud_templates t ON t.id=ci.template_id
		WHERE j.state='running' AND a.runner_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []runningJobRef
	for rows.Next() {
		var r runningJobRef
		if err := rows.Scan(&r.runnerID, &r.runID, &r.key.repoID, &r.key.workflow, &r.key.jobName, &r.key.platform, &r.machineSpec, &r.startedAt); err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	return refs, rows.Err()
}

const (
	queryDurationL1L2SQL = `WITH wf_keys(repo_id, workflow) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[])
		),
		job_keys(repo_id, workflow, job_name, platform) AS (
			SELECT * FROM unnest($3::bigint[], $4::text[], $5::text[], $6::text[])
		),
		recent_runs AS MATERIALIZED (
			SELECT w.repo_id, w.workflow, rr.id AS run_id
			FROM wf_keys w
			CROSS JOIN LATERAL (
				SELECT r.id
				FROM runs r
				WHERE r.repo_id = w.repo_id AND r.workflow = w.workflow
				ORDER BY r.id DESC
				LIMIT $7
			) rr
		),
		samples AS MATERIALIZED (
			SELECT k.repo_id, k.workflow, k.job_name, k.platform,
				coalesce(nullif(btrim(a.machine_type), ''), nullif(btrim(t.provider_config->>'machine_type'), ''), nullif(btrim(t.name), '')) AS machine_spec,
				greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
				a.finished_at, a.id
			FROM recent_runs rr
			JOIN jobs j ON j.run_id = rr.run_id
			JOIN job_keys k ON k.repo_id = rr.repo_id AND k.workflow = rr.workflow AND k.job_name = j.job_name AND k.platform = j.platform
			JOIN attempts a ON a.job_id = j.id
			LEFT JOIN ci_runners c ON c.runner_id = a.runner_id
			LEFT JOIN cloud_instances ci ON ci.id = c.cloud_instance_id
			LEFT JOIN cloud_templates t ON t.id = ci.template_id
			WHERE a.outcome = 'succeeded' AND a.finished_at IS NOT NULL
		),
		l1_ranked AS (
			SELECT repo_id, workflow, job_name, platform, machine_spec, dur_sec,
				row_number() OVER (
					PARTITION BY repo_id, workflow, job_name, platform, machine_spec
					ORDER BY finished_at DESC, id DESC
				) AS rn
			FROM samples
			WHERE machine_spec IS NOT NULL
		),
		l2_ranked AS (
			SELECT repo_id, workflow, job_name, platform, dur_sec,
				row_number() OVER (
					PARTITION BY repo_id, workflow, job_name, platform
					ORDER BY finished_at DESC, id DESC
				) AS rn
			FROM samples
		)
		SELECT 1 AS lvl, repo_id, workflow, job_name, platform, machine_spec,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM l1_ranked
		WHERE rn <= $8
		GROUP BY repo_id, workflow, job_name, platform, machine_spec
		HAVING count(*) >= $9
		UNION ALL
		SELECT 2 AS lvl, repo_id, workflow, job_name, platform, '' AS machine_spec,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM l2_ranked
		WHERE rn <= $8
		GROUP BY repo_id, workflow, job_name, platform`

	queryDurationL3SQL = `WITH rp_keys(repo_id, platform) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[])
		),
		recent_runs AS MATERIALIZED (
			SELECT u.repo_id, rr.id AS run_id
			FROM unnest($3::bigint[]) AS u(repo_id)
			CROSS JOIN LATERAL (
				SELECT r.id
				FROM runs r
				WHERE r.repo_id = u.repo_id
				ORDER BY r.id DESC
				LIMIT $4
			) rr
		),
		ranked AS (
			SELECT k.repo_id, k.platform,
				greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
				row_number() OVER (
					PARTITION BY k.repo_id, k.platform
					ORDER BY a.finished_at DESC, a.id DESC
				) AS rn
			FROM recent_runs rr
			JOIN jobs j ON j.run_id = rr.run_id
			JOIN rp_keys k ON k.repo_id = rr.repo_id AND k.platform = j.platform
			JOIN attempts a ON a.job_id = j.id
			WHERE a.outcome = 'succeeded' AND a.finished_at IS NOT NULL
		)
		SELECT repo_id, platform,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM ranked
		WHERE rn <= $5
		GROUP BY repo_id, platform`

	queryTemplateBootMediansSQL = `SELECT t.template_id,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY recent.boot_sec)
		FROM unnest($1::bigint[]) AS t(template_id)
		CROSS JOIN LATERAL (
			SELECT greatest(extract(epoch FROM (ci.booted_at - ci.created_at)), 0) AS boot_sec
			FROM cloud_instances ci
			WHERE ci.template_id = t.template_id AND ci.booted_at IS NOT NULL
			ORDER BY ci.booted_at DESC, ci.id DESC
			LIMIT $2
		) recent
		GROUP BY t.template_id`
)

type repoWorkflowKey struct {
	repoID   int64
	workflow string
}

func queryJobDurationProfiles(ctx context.Context, q store.Querier, keys []jobDurationKey) (durationEstimates, error) {
	est := durationEstimates{
		bySpec:         map[jobDurationSpecKey]time.Duration{},
		byJob:          map[jobDurationKey]time.Duration{},
		byRepoPlatform: map[repoPlatformKey]time.Duration{},
	}
	if len(keys) == 0 {
		return est, nil
	}

	seenKey := make(map[jobDurationKey]struct{}, len(keys))
	repoIDs := make([]int64, 0, len(keys))
	workflows := make([]string, 0, len(keys))
	jobNames := make([]string, 0, len(keys))
	platforms := make([]string, 0, len(keys))

	seenWF := make(map[repoWorkflowKey]struct{}, len(keys))
	wfRepoIDs := make([]int64, 0, len(keys))
	wfNames := make([]string, 0, len(keys))

	seenRP := make(map[repoPlatformKey]struct{}, len(keys))
	rpRepoIDs := make([]int64, 0, len(keys))
	rpPlatforms := make([]string, 0, len(keys))
	seenRepo := make(map[int64]struct{}, len(keys))
	uniqueRepos := make([]int64, 0, len(keys))

	for _, k := range keys {
		if _, ok := seenKey[k]; !ok {
			seenKey[k] = struct{}{}
			repoIDs = append(repoIDs, k.repoID)
			workflows = append(workflows, k.workflow)
			jobNames = append(jobNames, k.jobName)
			platforms = append(platforms, k.platform)
		}
		wf := repoWorkflowKey{repoID: k.repoID, workflow: k.workflow}
		if _, ok := seenWF[wf]; !ok {
			seenWF[wf] = struct{}{}
			wfRepoIDs = append(wfRepoIDs, wf.repoID)
			wfNames = append(wfNames, wf.workflow)
		}
		rp := repoPlatformKey{repoID: k.repoID, platform: k.platform}
		if _, ok := seenRP[rp]; !ok {
			seenRP[rp] = struct{}{}
			rpRepoIDs = append(rpRepoIDs, rp.repoID)
			rpPlatforms = append(rpPlatforms, rp.platform)
		}
		if _, ok := seenRepo[k.repoID]; !ok {
			seenRepo[k.repoID] = struct{}{}
			uniqueRepos = append(uniqueRepos, k.repoID)
		}
	}

	// Level 1 + Level 2 合并为单次有界采样：按去重 (repo_id, workflow) 命中 runs_repo_workflow_id 取最近 runs。
	rows, err := q.Query(ctx, queryDurationL1L2SQL,
		wfRepoIDs, wfNames, repoIDs, workflows, jobNames, platforms,
		historyRunScanLimit, historySampleLimit, machineSpecMinSamples)
	if err != nil {
		return durationEstimates{}, err
	}
	for rows.Next() {
		var (
			lvl         int
			k           jobDurationKey
			machineSpec string
			sec         float64
		)
		if err := rows.Scan(&lvl, &k.repoID, &k.workflow, &k.jobName, &k.platform, &machineSpec, &sec); err != nil {
			rows.Close()
			return durationEstimates{}, err
		}
		if sec <= 0 {
			continue
		}
		dur := time.Duration(sec * float64(time.Second))
		if lvl == 1 {
			est.bySpec[jobDurationSpecKey{
				repoID:      k.repoID,
				workflow:    k.workflow,
				jobName:     k.jobName,
				platform:    k.platform,
				machineSpec: machineSpec,
			}] = dur
		} else {
			est.byJob[k] = dur
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return durationEstimates{}, err
	}

	// Level 3: (repo_id, platform) 按去重 repo_id 命中 runs_repo 取最近 runs，样本 >= 1 取 P50。
	rpRows, err := q.Query(ctx, queryDurationL3SQL,
		rpRepoIDs, rpPlatforms, uniqueRepos, historyRunScanLimit, historySampleLimit)
	if err != nil {
		return durationEstimates{}, err
	}
	for rpRows.Next() {
		var (
			k   repoPlatformKey
			sec float64
		)
		if err := rpRows.Scan(&k.repoID, &k.platform, &sec); err != nil {
			rpRows.Close()
			return durationEstimates{}, err
		}
		if sec > 0 {
			est.byRepoPlatform[k] = time.Duration(sec * float64(time.Second))
		}
	}
	rpRows.Close()
	return est, rpRows.Err()
}

func queryTemplateBootMedians(ctx context.Context, q store.Querier, tplIDs []int64) (map[int64]time.Duration, error) {
	medians := make(map[int64]time.Duration, len(tplIDs))
	if len(tplIDs) == 0 {
		return medians, nil
	}
	uniqueIDs := make([]int64, 0, len(tplIDs))
	seen := make(map[int64]struct{}, len(tplIDs))
	for _, id := range tplIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	rows, err := q.Query(ctx, queryTemplateBootMediansSQL, uniqueIDs, historySampleLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			tplID int64
			sec   float64
		)
		if err := rows.Scan(&tplID, &sec); err != nil {
			return nil, err
		}
		if sec > 0 {
			medians[tplID] = time.Duration(sec * float64(time.Second))
		}
	}
	return medians, rows.Err()
}
