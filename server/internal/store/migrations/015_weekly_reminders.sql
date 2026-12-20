ALTER TABLE task_schedules
 DROP CONSTRAINT task_schedules_recurrence_check,
 ADD COLUMN week_days smallint[],
 ADD CONSTRAINT task_schedules_recurrence_check CHECK (
   (recurrence IN ('once', 'daily', 'weekdays') AND week_days IS NULL)
   OR (recurrence = 'weekly' AND week_days IS NOT NULL
       AND cardinality(week_days) BETWEEN 1 AND 7
       AND week_days <@ ARRAY[1,2,3,4,5,6,7]::smallint[])
 );
