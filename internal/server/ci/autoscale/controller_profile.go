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

func queryJobDurationProfiles(ctx context.Context, q store.Querier, keys []jobDurationKey) (durationEstimates, error) {
	est := durationEstimates{
		bySpec:         map[jobDurationSpecKey]time.Duration{},
		byJob:          map[jobDurationKey]time.Duration{},
		byRepoPlatform: map[repoPlatformKey]time.Duration{},
	}
	if len(keys) == 0 {
		return est, nil
	}
	repoIDs := make([]int64, len(keys))
	workflows := make([]string, len(keys))
	jobNames := make([]string, len(keys))
	platforms := make([]string, len(keys))
	seenRP := make(map[repoPlatformKey]struct{}, len(keys))
	rpRepoIDs := make([]int64, 0, len(keys))
	rpPlatforms := make([]string, 0, len(keys))
	for i, k := range keys {
		repoIDs[i] = k.repoID
		workflows[i] = k.workflow
		jobNames[i] = k.jobName
		platforms[i] = k.platform
		rp := repoPlatformKey{repoID: k.repoID, platform: k.platform}
		if _, ok := seenRP[rp]; !ok {
			seenRP[rp] = struct{}{}
			rpRepoIDs = append(rpRepoIDs, rp.repoID)
			rpPlatforms = append(rpPlatforms, rp.platform)
		}
	}

	// Level 1: (repo_id, workflow, job_name, platform, machine_spec)，样本 >= 3 取 P50
	specRows, err := q.Query(ctx, `WITH keys(repo_id, workflow, job_name, platform) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[])
		),
		samples AS (
			SELECT k.repo_id, k.workflow, k.job_name, k.platform,
				coalesce(nullif(btrim(a.machine_type), ''), nullif(btrim(t.provider_config->>'machine_type'), ''), nullif(btrim(t.name), '')) AS machine_spec,
				greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
				a.finished_at, a.id
			FROM keys k
			JOIN runs r ON r.repo_id=k.repo_id AND r.workflow=k.workflow
			JOIN jobs j ON j.run_id=r.id AND j.job_name=k.job_name AND j.platform=k.platform
			JOIN attempts a ON a.job_id=j.id
			LEFT JOIN ci_runners c ON c.runner_id=a.runner_id
			LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
			LEFT JOIN cloud_templates t ON t.id=ci.template_id
			WHERE a.outcome='succeeded' AND a.finished_at IS NOT NULL
		),
		ranked AS (
			SELECT repo_id, workflow, job_name, platform, machine_spec, dur_sec,
				row_number() OVER (
					PARTITION BY repo_id, workflow, job_name, platform, machine_spec
					ORDER BY finished_at DESC, id DESC
				) AS rn
			FROM samples
			WHERE machine_spec IS NOT NULL
		)
		SELECT repo_id, workflow, job_name, platform, machine_spec,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM ranked
		WHERE rn <= $5
		GROUP BY repo_id, workflow, job_name, platform, machine_spec
		HAVING count(*) >= $6`,
		repoIDs, workflows, jobNames, platforms, historySampleLimit, machineSpecMinSamples)
	if err != nil {
		return durationEstimates{}, err
	}
	for specRows.Next() {
		var (
			k   jobDurationSpecKey
			sec float64
		)
		if err := specRows.Scan(&k.repoID, &k.workflow, &k.jobName, &k.platform, &k.machineSpec, &sec); err != nil {
			specRows.Close()
			return durationEstimates{}, err
		}
		if sec > 0 {
			est.bySpec[k] = time.Duration(sec * float64(time.Second))
		}
	}
	specRows.Close()
	if err := specRows.Err(); err != nil {
		return durationEstimates{}, err
	}

	// Level 2: (repo_id, workflow, job_name, platform)，样本 >= 1 取 P50
	jobRows, err := q.Query(ctx, `WITH keys(repo_id, workflow, job_name, platform) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[])
		),
		ranked AS (
			SELECT k.repo_id, k.workflow, k.job_name, k.platform,
				greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
				row_number() OVER (
					PARTITION BY k.repo_id, k.workflow, k.job_name, k.platform
					ORDER BY a.finished_at DESC, a.id DESC
				) AS rn
			FROM keys k
			JOIN runs r ON r.repo_id=k.repo_id AND r.workflow=k.workflow
			JOIN jobs j ON j.run_id=r.id AND j.job_name=k.job_name AND j.platform=k.platform
			JOIN attempts a ON a.job_id=j.id
			WHERE a.outcome='succeeded' AND a.finished_at IS NOT NULL
		)
		SELECT repo_id, workflow, job_name, platform,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM ranked
		WHERE rn <= $5
		GROUP BY repo_id, workflow, job_name, platform`,
		repoIDs, workflows, jobNames, platforms, historySampleLimit)
	if err != nil {
		return durationEstimates{}, err
	}
	for jobRows.Next() {
		var (
			k   jobDurationKey
			sec float64
		)
		if err := jobRows.Scan(&k.repoID, &k.workflow, &k.jobName, &k.platform, &sec); err != nil {
			jobRows.Close()
			return durationEstimates{}, err
		}
		if sec > 0 {
			est.byJob[k] = time.Duration(sec * float64(time.Second))
		}
	}
	jobRows.Close()
	if err := jobRows.Err(); err != nil {
		return durationEstimates{}, err
	}

	// Level 3: (repo_id, platform)，样本 >= 1 取 P50
	rpRows, err := q.Query(ctx, `WITH keys(repo_id, platform) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[])
		),
		ranked AS (
			SELECT k.repo_id, k.platform,
				greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
				row_number() OVER (
					PARTITION BY k.repo_id, k.platform
					ORDER BY a.finished_at DESC, a.id DESC
				) AS rn
			FROM keys k
			JOIN runs r ON r.repo_id=k.repo_id
			JOIN jobs j ON j.run_id=r.id AND j.platform=k.platform
			JOIN attempts a ON a.job_id=j.id
			WHERE a.outcome='succeeded' AND a.finished_at IS NOT NULL
		)
		SELECT repo_id, platform,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM ranked
		WHERE rn <= $3
		GROUP BY repo_id, platform`,
		rpRepoIDs, rpPlatforms, historySampleLimit)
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
	rows, err := q.Query(ctx, `WITH ranked AS (
			SELECT template_id,
				greatest(extract(epoch FROM (booted_at - created_at)), 0) AS boot_sec,
				row_number() OVER (
					PARTITION BY template_id
					ORDER BY booted_at DESC, id DESC
				) AS rn
			FROM cloud_instances
			WHERE template_id=ANY($1) AND booted_at IS NOT NULL
		)
		SELECT template_id,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY boot_sec)
		FROM ranked
		WHERE rn <= $2
		GROUP BY template_id`, tplIDs, historySampleLimit)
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
