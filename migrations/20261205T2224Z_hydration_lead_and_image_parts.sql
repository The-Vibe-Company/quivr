-- hydration_lead_and_image_parts
-- Expand only: keep the previous binary compatible. See docs/agents/migrations.md.

ALTER TABLE segmentations ADD COLUMN lead_text_sha256 text;
ALTER TABLE record_versions ADD COLUMN has_image_parts boolean;
ALTER TABLE record_versions ADD COLUMN image_parts_materialized_at timestamptz;
