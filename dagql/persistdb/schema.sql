CREATE TABLE IF NOT EXISTS meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT, WITHOUT ROWID;

-- save_log names the units each save wrote or deleted, for a reader process
-- that follows the store while another process writes it. A save writes it,
-- in its own transaction, only while a follower is attached
-- (Cache.AttachFollower), so it is empty otherwise. seq is the save's number
-- (meta's save_seq), kind says what id and key name (persistdb.SaveLog*), and
-- gone is 1 for a unit the save deleted, 0 for one it wrote.
CREATE TABLE IF NOT EXISTS save_log (
    seq INTEGER NOT NULL,
    kind INTEGER NOT NULL,
    id INTEGER NOT NULL,
    key TEXT NOT NULL DEFAULT '',
    gone INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(seq, kind, id, key)
) STRICT, WITHOUT ROWID;

-- results are each entry's own fields. Its record, which is most of its
-- bytes and changes rarely, is in result_records, so that a save writing a
-- change of the entry's fields, such as its last use, leaves its record as it
-- is.
CREATE TABLE IF NOT EXISTS results (
    id INTEGER PRIMARY KEY,
    output_effect_ids_json TEXT NOT NULL DEFAULT '[]',
    expires_at_unix INTEGER NOT NULL DEFAULT 0,
    replacements INTEGER NOT NULL DEFAULT 0,
    indexed INTEGER NOT NULL DEFAULT 0,
    cloud_holding_number INTEGER NOT NULL DEFAULT 0,
    cloud_holding_stored INTEGER NOT NULL DEFAULT 0,
    cloud_holding_expires_at_unix INTEGER NOT NULL DEFAULT 0,
    created_at_unix_nano INTEGER NOT NULL,
    last_used_at_unix_nano INTEGER NOT NULL,
    record_type TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    change_stamp INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE IF NOT EXISTS result_records (
    result_id INTEGER PRIMARY KEY,
    call_frame_json TEXT NOT NULL,
    self_payload BLOB NOT NULL,
    FOREIGN KEY(result_id) REFERENCES results(id) ON DELETE CASCADE
) STRICT;

CREATE TABLE IF NOT EXISTS eq_classes (
    id INTEGER PRIMARY KEY
) STRICT;

CREATE TABLE IF NOT EXISTS eq_class_digests (
    eq_class_id INTEGER NOT NULL,
    digest TEXT NOT NULL,
    label TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(eq_class_id, digest, label),
    FOREIGN KEY(eq_class_id) REFERENCES eq_classes(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS terms (
    id INTEGER PRIMARY KEY,
    self_digest TEXT NOT NULL,
    term_digest TEXT NOT NULL,
    output_eq_class_id INTEGER NOT NULL,
    FOREIGN KEY(output_eq_class_id) REFERENCES eq_classes(id) ON DELETE CASCADE
) STRICT;

CREATE TABLE IF NOT EXISTS term_inputs (
    term_id INTEGER NOT NULL,
    position INTEGER NOT NULL,
    input_eq_class_id INTEGER NOT NULL,
    provenance_kind TEXT NOT NULL,
    PRIMARY KEY(term_id, position),
    FOREIGN KEY(term_id) REFERENCES terms(id) ON DELETE CASCADE,
    FOREIGN KEY(input_eq_class_id) REFERENCES eq_classes(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS result_output_eq_classes (
    result_id INTEGER NOT NULL,
    eq_class_id INTEGER NOT NULL,
    PRIMARY KEY(result_id, eq_class_id),
    FOREIGN KEY(result_id) REFERENCES results(id) ON DELETE CASCADE,
    FOREIGN KEY(eq_class_id) REFERENCES eq_classes(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS result_deps (
    parent_result_id INTEGER NOT NULL,
    dep_result_id INTEGER NOT NULL,
    PRIMARY KEY(parent_result_id, dep_result_id),
    FOREIGN KEY(parent_result_id) REFERENCES results(id) ON DELETE CASCADE,
    FOREIGN KEY(dep_result_id) REFERENCES results(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- result_calls are, on the Cloud, the calls engines reported returning an
-- entry other than their own: each call's identity as JSON, by request digest,
-- and when a span last reported it, in Unix nanoseconds.
-- A store from before the table has none, as no cache kept any.
CREATE TABLE IF NOT EXISTS result_calls (
    result_id INTEGER NOT NULL,
    request_digest TEXT NOT NULL,
    call TEXT NOT NULL,
    reported INTEGER NOT NULL,
    PRIMARY KEY(result_id, request_digest),
    FOREIGN KEY(result_id) REFERENCES results(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- result_reads are, on the Cloud, what the calls that returned an entry read
-- (the read records of module functions' calls): one row for each record, by
-- its key, which is a digest of the record. inputs is empty for the records of
-- the calls that made the entry; for a call that returned it, it names what the
-- record reads for, and reported is when a span last reported it, in Unix
-- nanoseconds. reads is the record as compressed JSON, and plan_digest the plan
-- it read by (read_plans).
CREATE TABLE IF NOT EXISTS result_reads (
    result_id INTEGER NOT NULL,
    inputs TEXT NOT NULL,
    read_key TEXT NOT NULL,
    plan_digest TEXT NOT NULL,
    reads BLOB NOT NULL,
    reported INTEGER NOT NULL,
    PRIMARY KEY(result_id, inputs, read_key),
    FOREIGN KEY(result_id) REFERENCES results(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- result_taught are, on the Cloud, the content digests holdings' spans taught
-- an entry, in the order they were taught, and whether the entry's frame had
-- taken each when it was saved. A store from before the table has none, as
-- no cache kept any.
CREATE TABLE IF NOT EXISTS result_taught (
    result_id INTEGER NOT NULL,
    position INTEGER NOT NULL,
    digest TEXT NOT NULL,
    given INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(result_id, position),
    FOREIGN KEY(result_id) REFERENCES results(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS persisted_edges (
    result_id INTEGER PRIMARY KEY,
    created_at_unix_nano INTEGER NOT NULL,
    expires_at_unix INTEGER NOT NULL DEFAULT 0,
    unpruneable INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY(result_id) REFERENCES results(id) ON DELETE CASCADE
) STRICT;

CREATE TABLE IF NOT EXISTS result_snapshot_links (
    result_id INTEGER NOT NULL,
    ref_key TEXT NOT NULL,
    role TEXT NOT NULL,
    output_path TEXT NOT NULL,
    PRIMARY KEY(result_id, output_path, role),
    FOREIGN KEY(result_id) REFERENCES results(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS snapshot_content_links (
    snapshot_id TEXT NOT NULL,
    digest TEXT NOT NULL,
    PRIMARY KEY(snapshot_id, digest)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS snapshot_content_hashes (
    snapshot_id TEXT PRIMARY KEY,
    data BLOB NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS imported_layer_blob_index (
    parent_snapshot_id TEXT NOT NULL,
    blob_digest TEXT NOT NULL,
    snapshot_id TEXT NOT NULL,
    PRIMARY KEY(parent_snapshot_id, blob_digest)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS imported_layer_diff_index (
    parent_snapshot_id TEXT NOT NULL,
    diff_id TEXT NOT NULL,
    snapshot_id TEXT NOT NULL,
    PRIMARY KEY(parent_snapshot_id, diff_id)
) STRICT, WITHOUT ROWID;

-- read_plans are the plans calls of module functions read by
-- (dagql.ReadPlan): the steps as JSON, by the plan's digest, which is of the
-- steps alone. A plan is saved once, whatever number of bases read by it.
CREATE TABLE IF NOT EXISTS read_plans (
    digest TEXT PRIMARY KEY,
    plan_json BLOB NOT NULL
) STRICT, WITHOUT ROWID;

-- read_plan_slots are the plans a base holds, with when the base last used
-- each: the use is the base's, and the plan is shared.
CREATE TABLE IF NOT EXISTS read_plan_slots (
    base_self_digest TEXT NOT NULL,
    plan_digest TEXT NOT NULL,
    last_used_at_unix_nano INTEGER NOT NULL,
    PRIMARY KEY(base_self_digest, plan_digest),
    FOREIGN KEY(plan_digest) REFERENCES read_plans(digest) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- read_terms are what calls of module functions read: the result a call
-- returned, the plan it read by, and the classes of its answers
-- (read_term_inputs). They are not terms of the e-graph (terms): two with the
-- same plan and classes are two answers to one question. return_json is how a
-- call at another commit is given the target, empty when it is given the
-- target itself, and own_call whether the call made its target's entry.
CREATE TABLE IF NOT EXISTS read_terms (
    id INTEGER PRIMARY KEY,
    target_result_id INTEGER NOT NULL,
    base_self_digest TEXT NOT NULL,
    plan_digest TEXT NOT NULL,
    non_rev_count INTEGER NOT NULL,
    return_json BLOB NOT NULL DEFAULT X'',
    own_call INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY(target_result_id) REFERENCES results(id) ON DELETE CASCADE,
    FOREIGN KEY(base_self_digest, plan_digest) REFERENCES read_plan_slots(base_self_digest, plan_digest) ON DELETE CASCADE
) STRICT;

-- read_term_inputs are a read term's classes in order: those of the call's
-- inputs that don't carry the commit, then those of the answers.
CREATE TABLE IF NOT EXISTS read_term_inputs (
    read_term_id INTEGER NOT NULL,
    position INTEGER NOT NULL,
    input_eq_class_id INTEGER NOT NULL,
    PRIMARY KEY(read_term_id, position),
    FOREIGN KEY(read_term_id) REFERENCES read_terms(id) ON DELETE CASCADE,
    FOREIGN KEY(input_eq_class_id) REFERENCES eq_classes(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
