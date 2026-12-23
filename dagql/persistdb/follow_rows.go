package persistdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// The rows of chosen units, for a process that follows a store while another
// writes it (dagql.Cache.CatchUpFollower): the rows each list function above
// reads for every unit, read for the units named. Each takes the numbers, or
// the keys, of the units in one JSON array that the database unpacks, so that
// the number of units is not bounded by the number of variables of a
// statement, and the rows are read through the units' own indexes.

// jsonArray is the one value that stands for a list of numbers or keys in a
// statement (json_each).
func jsonArray[T int64 | string](list []T) string {
	if len(list) == 0 {
		return "[]"
	}
	data, err := json.Marshal(list)
	if err != nil {
		panic(fmt.Sprintf("encode %T list: %v", list, err))
	}
	return string(data)
}

func selectFor[T any](ctx context.Context, q *Queries, query, list string, scan func(*sql.Rows, *T) error) ([]T, error) {
	rows, err := q.db.QueryContext(ctx, query, list)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var row T
		if err := scan(rows, &row); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

const inList = `(SELECT value FROM json_each(?))`

// EachMirrorResultFor is EachMirrorResult for the entries numbered ids.
func (q *Queries) EachMirrorResultFor(ctx context.Context, ids []int64, fn func(MirrorResult) error) error {
	return q.eachMirrorResult(ctx, listMirrorResultsFor, fn, jsonArray(ids))
}

const listMirrorResultsFor = `
SELECT
	r.id, COALESCE(rr.call_frame_json, ''), COALESCE(rr.self_payload, X''), r.output_effect_ids_json,
	r.expires_at_unix, r.replacements, r.indexed, r.cloud_holding_number,
	r.cloud_holding_stored, r.cloud_holding_expires_at_unix,
	r.created_at_unix_nano, r.last_used_at_unix_nano, r.record_type, r.description,
	r.change_stamp
FROM results r LEFT JOIN result_records rr ON rr.result_id = r.id
WHERE r.id IN ` + inList + `
ORDER BY r.id
`

// ListMirrorEqClassesFor reads the rows of the classes numbered ids that the
// store holds.
func (q *Queries) ListMirrorEqClassesFor(ctx context.Context, ids []int64) ([]MirrorEqClass, error) {
	return selectFor(ctx, q, `SELECT id FROM eq_classes WHERE id IN `+inList+` ORDER BY id`, jsonArray(ids),
		func(r *sql.Rows, row *MirrorEqClass) error { return r.Scan(&row.ID) })
}

// ListMirrorEqClassDigestsFor reads the digests of the classes numbered ids.
func (q *Queries) ListMirrorEqClassDigestsFor(ctx context.Context, ids []int64) ([]MirrorEqClassDigest, error) {
	return selectFor(ctx, q, `SELECT eq_class_id, digest, label FROM eq_class_digests WHERE eq_class_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorEqClassDigest) error {
			return r.Scan(&row.EqClassID, &row.Digest, &row.Label)
		})
}

// ListMirrorTermsFor reads the terms numbered ids.
func (q *Queries) ListMirrorTermsFor(ctx context.Context, ids []int64) ([]MirrorTerm, error) {
	return selectFor(ctx, q, `SELECT id, self_digest, term_digest, output_eq_class_id FROM terms WHERE id IN `+inList+` ORDER BY id`, jsonArray(ids),
		func(r *sql.Rows, row *MirrorTerm) error {
			return r.Scan(&row.ID, &row.SelfDigest, &row.TermDigest, &row.OutputEqClassID)
		})
}

// ListMirrorTermInputsFor reads the inputs of the terms numbered ids.
func (q *Queries) ListMirrorTermInputsFor(ctx context.Context, ids []int64) ([]MirrorTermInput, error) {
	return selectFor(ctx, q, `SELECT term_id, position, input_eq_class_id, provenance_kind FROM term_inputs WHERE term_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorTermInput) error {
			return r.Scan(&row.TermID, &row.Position, &row.InputEqClassID, &row.ProvenanceKind)
		})
}

// ListMirrorResultCallsFor reads the kept calls of the entries numbered ids.
func (q *Queries) ListMirrorResultCallsFor(ctx context.Context, ids []int64) ([]MirrorResultCall, error) {
	return selectFor(ctx, q, `SELECT result_id, request_digest, call, reported FROM result_calls WHERE result_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorResultCall) error {
			return r.Scan(&row.ResultID, &row.RequestDigest, &row.Call, &row.Reported)
		})
}

// ListMirrorResultReadsFor reads the kept read records of the entries numbered ids.
func (q *Queries) ListMirrorResultReadsFor(ctx context.Context, ids []int64) ([]MirrorResultRead, error) {
	return selectFor(ctx, q, `SELECT result_id, inputs, read_key, plan_digest, reads, reported FROM result_reads WHERE result_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorResultRead) error {
			return r.Scan(&row.ResultID, &row.Inputs, &row.ReadKey, &row.PlanDigest, &row.Reads, &row.Reported)
		})
}

// ListMirrorResultTaughtFor reads the taught content digests of the entries
// numbered ids, in order.
func (q *Queries) ListMirrorResultTaughtFor(ctx context.Context, ids []int64) ([]MirrorResultTaught, error) {
	return selectFor(ctx, q, `SELECT result_id, position, digest, given FROM result_taught WHERE result_id IN `+inList+` ORDER BY result_id, position`, jsonArray(ids),
		func(r *sql.Rows, row *MirrorResultTaught) error {
			return r.Scan(&row.ResultID, &row.Position, &row.Digest, &row.Given)
		})
}

// ListMirrorPersistedEdgesFor reads the retention edges of the entries
// numbered ids.
func (q *Queries) ListMirrorPersistedEdgesFor(ctx context.Context, ids []int64) ([]MirrorPersistedEdge, error) {
	return selectFor(ctx, q, `SELECT result_id, created_at_unix_nano, expires_at_unix, unpruneable FROM persisted_edges WHERE result_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorPersistedEdge) error {
			return r.Scan(&row.ResultID, &row.CreatedAtUnixNano, &row.ExpiresAtUnix, &row.Unpruneable)
		})
}

// ListMirrorResultOutputEqClassesFor reads the output classes of the entries
// numbered ids.
func (q *Queries) ListMirrorResultOutputEqClassesFor(ctx context.Context, ids []int64) ([]MirrorResultOutputEqClass, error) {
	return selectFor(ctx, q, `SELECT result_id, eq_class_id FROM result_output_eq_classes WHERE result_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorResultOutputEqClass) error { return r.Scan(&row.ResultID, &row.EqClassID) })
}

// ListMirrorResultDepsFor reads the dependencies of the entries numbered ids.
func (q *Queries) ListMirrorResultDepsFor(ctx context.Context, ids []int64) ([]MirrorResultDep, error) {
	return selectFor(ctx, q, `SELECT parent_result_id, dep_result_id FROM result_deps WHERE parent_result_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorResultDep) error { return r.Scan(&row.ParentResultID, &row.DepResultID) })
}

// ListMirrorResultSnapshotLinksFor reads the snapshot links of the entries
// numbered ids.
func (q *Queries) ListMirrorResultSnapshotLinksFor(ctx context.Context, ids []int64) ([]MirrorResultSnapshotLink, error) {
	return selectFor(ctx, q, `SELECT result_id, ref_key, role, output_path FROM result_snapshot_links WHERE result_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorResultSnapshotLink) error {
			return r.Scan(&row.ResultID, &row.RefKey, &row.Role, &row.OutputPath)
		})
}

// ListMirrorReadTermsFor reads the read terms numbered ids.
func (q *Queries) ListMirrorReadTermsFor(ctx context.Context, ids []int64) ([]MirrorReadTerm, error) {
	return selectFor(ctx, q, `SELECT id, target_result_id, base_self_digest, plan_digest, non_rev_count, return_json, own_call FROM read_terms WHERE id IN `+inList+` ORDER BY id`, jsonArray(ids),
		func(r *sql.Rows, row *MirrorReadTerm) error {
			return r.Scan(&row.ID, &row.TargetResultID, &row.BaseSelfDigest, &row.PlanDigest, &row.NonRevCount, &row.ReturnJSON, &row.OwnCall)
		})
}

// ListMirrorReadTermInputsFor reads the inputs of the read terms numbered ids.
func (q *Queries) ListMirrorReadTermInputsFor(ctx context.Context, ids []int64) ([]MirrorReadTermInput, error) {
	return selectFor(ctx, q, `SELECT read_term_id, position, input_eq_class_id FROM read_term_inputs WHERE read_term_id IN `+inList, jsonArray(ids),
		func(r *sql.Rows, row *MirrorReadTermInput) error {
			return r.Scan(&row.ReadTermID, &row.Position, &row.InputEqClassID)
		})
}

// ListMirrorReadPlansFor reads the plans with the digests given.
func (q *Queries) ListMirrorReadPlansFor(ctx context.Context, digests []string) ([]MirrorReadPlan, error) {
	return selectFor(ctx, q, `SELECT digest, plan_json FROM read_plans WHERE digest IN `+inList, jsonArray(digests),
		func(r *sql.Rows, row *MirrorReadPlan) error { return r.Scan(&row.Digest, &row.PlanJSON) })
}

// ListMirrorReadPlanSlotsFor reads the uses of plans by the bases given: all of
// each base's.
func (q *Queries) ListMirrorReadPlanSlotsFor(ctx context.Context, bases []string) ([]MirrorReadPlanSlot, error) {
	return selectFor(ctx, q, `SELECT base_self_digest, plan_digest, last_used_at_unix_nano FROM read_plan_slots WHERE base_self_digest IN `+inList, jsonArray(bases),
		func(r *sql.Rows, row *MirrorReadPlanSlot) error {
			return r.Scan(&row.BaseSelfDigest, &row.PlanDigest, &row.LastUsedAtUnixNano)
		})
}

// MaxMirrorTermID is the highest number a term the store holds has, or 0.
func (q *Queries) MaxMirrorTermID(ctx context.Context) (int64, error) {
	var id int64
	err := q.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM terms`).Scan(&id)
	return id, err
}

// MaxMirrorReadTermID is the highest number a read term the store holds has,
// or 0.
func (q *Queries) MaxMirrorReadTermID(ctx context.Context) (int64, error) {
	var id int64
	err := q.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM read_terms`).Scan(&id)
	return id, err
}

// MirrorStoreEmpty reports whether the store holds no entry, no class and no
// term: a store a restore reads nothing from.
func (q *Queries) MirrorStoreEmpty(ctx context.Context) (bool, error) {
	var held bool
	err := q.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM results) OR EXISTS(SELECT 1 FROM eq_classes) OR EXISTS(SELECT 1 FROM terms)`).Scan(&held)
	return !held, err
}
