-- 0009_evaluation.down.sql
-- Revert CTX-005 Quality Evaluation schema. Drop in FK-dependency order.

DROP TABLE IF EXISTS evaluation_results;
DROP TABLE IF EXISTS evaluation_runs;
DROP TABLE IF EXISTS evaluation_questions;
DROP TABLE IF EXISTS evaluation_sets;
