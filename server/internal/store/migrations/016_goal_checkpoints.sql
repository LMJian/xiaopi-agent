ALTER TABLE goal_review_windows
    ADD COLUMN checkpoint_target integer CHECK (checkpoint_target BETWEEN 1 AND 30);
