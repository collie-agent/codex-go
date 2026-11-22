CREATE TABLE IF NOT EXISTS conversation (
    conv_id VARCHAR(64) NOT NULL PRIMARY KEY,
    create_at DATETIME,
    update_at DATETIME
);

CREATE TABLE IF NOT EXISTS agent_run (
    run_id VARCHAR(64) NOT NULL PRIMARY KEY,
    conv_id VARCHAR(64) NOT NULL,
    goal LONGTEXT NOT NULL,
    status VARCHAR(16) NOT NULL,
    result JSON,
    error LONGTEXT,
    failure_type VARCHAR(32),
    mode VARCHAR(32),
    completion_criteria JSON,
    workspace LONGTEXT NOT NULL,
    create_at DATETIME,
    update_at DATETIME,
    planning_context LONGTEXT,
    multi_agent_checkpoint JSON,
    CONSTRAINT fk_agent_run_conversation FOREIGN KEY (conv_id) REFERENCES conversation(conv_id)
);

CREATE TABLE IF NOT EXISTS step_execution (
    execution_id VARCHAR(64),
    step_id VARCHAR(128) NOT NULL,
    run_id VARCHAR(64) NOT NULL,
    status VARCHAR(16) NOT NULL,
    intent LONGTEXT NOT NULL,
    completion_criteria LONGTEXT NOT NULL,
    completion_evidence JSON,
    observation JSON,
    position BIGINT NOT NULL,
    revision BIGINT NOT NULL,
    create_at DATETIME,
    update_at DATETIME,
    PRIMARY KEY (step_id, run_id),
    CONSTRAINT fk_step_execution_agent_run FOREIGN KEY (run_id) REFERENCES agent_run(run_id)
);

CREATE TABLE IF NOT EXISTS execution_instance (
    execution_id VARCHAR(64) NOT NULL PRIMARY KEY,
    run_id VARCHAR(64),
    result JSON,
    compaction JSON,
    progress JSON,
    create_at DATETIME,
    update_at DATETIME
);

CREATE TABLE IF NOT EXISTS tool_execution (
    execution_id VARCHAR(64) NOT NULL,
    call_id VARCHAR(255),
    run_id VARCHAR(64),
    position BIGINT NOT NULL,
    name VARCHAR(255),
    arguments LONGTEXT,
    batch BIGINT,
    batch_position BIGINT,
    status VARCHAR(32),
    result LONGTEXT,
    error LONGTEXT,
    payload JSON,
    create_at DATETIME,
    update_at DATETIME,
    PRIMARY KEY (execution_id, position)
);

CREATE INDEX IF NOT EXISTS idx_agent_run_conv_id ON agent_run(conv_id);

CREATE INDEX IF NOT EXISTS idx_step_execution_run_id ON step_execution(run_id);

CREATE INDEX IF NOT EXISTS idx_execution_instance_run_id ON execution_instance(run_id);

CREATE INDEX IF NOT EXISTS idx_tool_execution_run_id ON tool_execution(run_id);
