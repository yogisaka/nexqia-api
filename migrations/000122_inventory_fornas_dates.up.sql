-- Fornas period as precise date range (legacy text fornas_period kept).
ALTER TABLE inventory.item
    ADD COLUMN fornas_start date,
    ADD COLUMN fornas_end date;
