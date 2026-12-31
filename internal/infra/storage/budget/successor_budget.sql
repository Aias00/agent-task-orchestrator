CREATE TABLE IF NOT EXISTS budget_group (
    group_id TEXT PRIMARY KEY,
    logical_key TEXT NOT NULL UNIQUE,
    head_key TEXT NOT NULL UNIQUE,
    ledger_version BIGINT NOT NULL CHECK(ledger_version>=0),
    source_cursor TEXT NOT NULL,
    history_sha TEXT NOT NULL,
    snapshot TEXT NOT NULL,
    history TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS budget_member (
    binding_key TEXT PRIMARY KEY,
    group_id TEXT NOT NULL REFERENCES budget_group(group_id),
    predecessor TEXT UNIQUE REFERENCES budget_member(binding_key),
    task_id TEXT NOT NULL,
    parent_id TEXT NOT NULL,
    child_key TEXT NOT NULL,
    generation BIGINT NOT NULL CHECK(generation>=0),
    location TEXT NOT NULL,
    UNIQUE(group_id,binding_key),
    UNIQUE(task_id,parent_id,child_key,generation),
    CHECK ((parent_id='' AND child_key='' AND generation=0) OR (parent_id<>'' AND child_key<>'' AND task_id<>parent_id))
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_successor_member_origin ON budget_member(parent_id,child_key)
    WHERE parent_id<>'' AND predecessor IS NULL;
CREATE TABLE IF NOT EXISTS budget_dimension (
    group_id TEXT NOT NULL REFERENCES budget_group(group_id),
    dimension TEXT NOT NULL,
    qualifier TEXT NOT NULL,
    series TEXT NOT NULL,
    cap BIGINT,
    consumed BIGINT NOT NULL CHECK(consumed>=0),
    reserved BIGINT NOT NULL CHECK(reserved>=0),
    version BIGINT NOT NULL CHECK(version>=0),
    last_event TEXT NOT NULL,
    PRIMARY KEY(group_id,dimension,qualifier,series),
    CHECK(cap IS NULL OR consumed+reserved<=cap)
);
CREATE TABLE IF NOT EXISTS budget_preparation (
    group_id TEXT NOT NULL,
    binding_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    prepare_id TEXT NOT NULL UNIQUE,
    preparation TEXT NOT NULL,
    applied_grant TEXT,
    PRIMARY KEY(group_id,binding_key,run_id),
    FOREIGN KEY(group_id,binding_key) REFERENCES budget_member(group_id,binding_key)
);
CREATE TABLE IF NOT EXISTS budget_action (
    permit_id TEXT PRIMARY KEY,
    group_id TEXT NOT NULL,
    binding_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    attempt BIGINT NOT NULL CHECK(attempt>0),
    stage TEXT NOT NULL,
    intent_id BIGINT NOT NULL CHECK(intent_id>0),
    slot_key TEXT NOT NULL UNIQUE,
    round_permit TEXT REFERENCES budget_action(permit_id),
    payload_sha TEXT NOT NULL,
    phase TEXT NOT NULL,
    version BIGINT NOT NULL,
    action_doc TEXT NOT NULL,
    outcome_ref BIGINT,
    result_sha TEXT,
    UNIQUE(group_id,binding_key,run_id,intent_id),
    UNIQUE(group_id,binding_key,run_id,outcome_ref),
    FOREIGN KEY(group_id,binding_key,run_id) REFERENCES budget_preparation(group_id,binding_key,run_id)
);
CREATE INDEX IF NOT EXISTS idx_successor_action_phase ON budget_action(group_id,phase);
CREATE TABLE IF NOT EXISTS budget_event (
    event_key TEXT PRIMARY KEY,
    group_id TEXT NOT NULL,
    binding_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    attempt BIGINT NOT NULL,
    instance TEXT NOT NULL,
    intent_id BIGINT NOT NULL,
    permit_id TEXT NOT NULL REFERENCES budget_action(permit_id),
    dimension TEXT NOT NULL,
    qualifier TEXT NOT NULL,
    series TEXT NOT NULL,
    units BIGINT NOT NULL CHECK(units>=0),
    delta BIGINT NOT NULL CHECK(delta>=0),
    state TEXT NOT NULL,
    payload_sha TEXT NOT NULL,
    outcome_ref BIGINT,
    settled_series TEXT,
    version BIGINT NOT NULL,
    UNIQUE(permit_id,dimension,qualifier,series),
    UNIQUE(group_id,binding_key,run_id,instance,outcome_ref,dimension,qualifier),
    FOREIGN KEY(group_id,dimension,qualifier,series) REFERENCES budget_dimension(group_id,dimension,qualifier,series),
    FOREIGN KEY(group_id,binding_key) REFERENCES budget_member(group_id,binding_key)
);
CREATE TABLE IF NOT EXISTS budget_issue (
    group_id TEXT NOT NULL REFERENCES budget_group(group_id),
    qualifier TEXT NOT NULL,
    detail TEXT NOT NULL,
    PRIMARY KEY(group_id,qualifier)
);
CREATE TABLE IF NOT EXISTS budget_grant (
    group_id TEXT NOT NULL,
    source_binding TEXT NOT NULL,
    question_id TEXT NOT NULL,
    answer_ref BIGINT NOT NULL,
    series TEXT NOT NULL,
    original_limit BIGINT NOT NULL,
    used_at_grant BIGINT NOT NULL,
    increment BIGINT NOT NULL CHECK(increment BETWEEN 1 AND 50),
    effective_limit BIGINT NOT NULL CHECK(effective_limit=used_at_grant+increment),
    approval TEXT NOT NULL,
    applied_event TEXT UNIQUE,
    PRIMARY KEY(group_id,source_binding,question_id),
    UNIQUE(group_id,source_binding,answer_ref),
    FOREIGN KEY(group_id,source_binding) REFERENCES budget_member(group_id,binding_key)
);
CREATE TABLE IF NOT EXISTS budget_repair (
    repair_id TEXT PRIMARY KEY,
    group_id TEXT NOT NULL REFERENCES budget_group(group_id),
    permit_id TEXT NOT NULL UNIQUE REFERENCES budget_action(permit_id),
    product_id TEXT NOT NULL,
    input_sha TEXT NOT NULL,
    claimed_by TEXT UNIQUE REFERENCES budget_action(permit_id)
);
CREATE TABLE IF NOT EXISTS budget_receipt (
    group_id TEXT NOT NULL REFERENCES budget_group(group_id),
    version BIGINT NOT NULL,
    receipt_key TEXT NOT NULL UNIQUE,
    request_sha TEXT NOT NULL,
    evidence TEXT NOT NULL,
    decision TEXT NOT NULL,
    PRIMARY KEY(group_id,version)
);
CREATE TABLE IF NOT EXISTS budget_contract (
    binding_key TEXT PRIMARY KEY REFERENCES budget_member(binding_key),
    source_binding TEXT NOT NULL UNIQUE REFERENCES budget_member(binding_key),
    intent_id TEXT NOT NULL UNIQUE,
    group_id TEXT NOT NULL,
    before_contract TEXT NOT NULL,
    before_reviewer TEXT,
    after_contract TEXT NOT NULL,
    after_reviewer TEXT,
    difference TEXT NOT NULL,
    source_doc TEXT NOT NULL,
    source_sha TEXT NOT NULL,
    identity_doc TEXT NOT NULL,
    digest TEXT NOT NULL,
    ledger_version BIGINT NOT NULL,
    FOREIGN KEY(group_id,binding_key) REFERENCES budget_member(group_id,binding_key),
    FOREIGN KEY(group_id,source_binding) REFERENCES budget_member(group_id,binding_key)
);
CREATE TABLE IF NOT EXISTS budget_delivery (
    delivery_key TEXT PRIMARY KEY,
    execution_key TEXT NOT NULL,
    local_task TEXT NOT NULL,
    run_id TEXT NOT NULL,
    instance TEXT NOT NULL,
    event_id BIGINT NOT NULL CHECK(event_id>0),
    event_sha TEXT NOT NULL,
    request_sha TEXT NOT NULL,
    request TEXT NOT NULL,
    decision TEXT,
    decision_sha TEXT,
    dispatch_claim TEXT UNIQUE,
    UNIQUE(execution_key,instance,run_id,event_id),
    CHECK((decision IS NULL)=(decision_sha IS NULL))
);
CREATE INDEX IF NOT EXISTS idx_successor_delivery_pending ON budget_delivery(local_task,instance,run_id,event_id) WHERE decision IS NULL;

CREATE TABLE IF NOT EXISTS budget_recheck (
    group_id TEXT NOT NULL,
    binding_key TEXT NOT NULL,
    qualifier TEXT NOT NULL,
    source_event BIGINT NOT NULL,
    observation BIGINT NOT NULL CHECK(observation>source_event),
    proof TEXT NOT NULL,
    PRIMARY KEY(group_id,binding_key,qualifier,observation),
    FOREIGN KEY(group_id,binding_key) REFERENCES budget_member(group_id,binding_key),
    FOREIGN KEY(group_id,qualifier) REFERENCES budget_issue(group_id,qualifier)
);
