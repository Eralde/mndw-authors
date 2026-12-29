-- Who decided a version that waited for review, and why. The time of the decision is the submission's own `closed_at`,
-- written by the same statement as `outcome` (`approved` or `rejected`) and `check_state`. The reason is empty for an
-- approval and 1 to 2000 characters for a rejection: the code checks the lower bound, the table the upper one. A
-- submission that was canceled, that failed, or that was settled by the service has no decider. `decision_hash` is the
-- hash of the build's archives (targets and checksums) that the administrator was shown and the decision is for.
ALTER TABLE plugin_submissions ADD COLUMN decided_by INTEGER REFERENCES accounts(id);

ALTER TABLE plugin_submissions ADD COLUMN decision_reason TEXT NOT NULL DEFAULT '' CHECK (length(decision_reason) <= 2000);

ALTER TABLE plugin_submissions ADD COLUMN decision_hash TEXT NOT NULL DEFAULT '' CHECK (length(decision_hash) IN (0, 64));
