-- Fondasi barang: kategori, pabrik, kolom gate penggunaan + backfill (spec §5.1).

BEGIN;

-- Blok A — inventory.category
CREATE TABLE inventory.category (
    id           uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id   uuid NOT NULL REFERENCES core.company(id),
    parent_id    uuid REFERENCES inventory.category(id),
    name         text NOT NULL,
    description  text,
    created_at   timestamptz NOT NULL DEFAULT now(),
    created_by   uuid,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    updated_by   uuid,
    deleted_at   timestamptz,
    deleted_by   uuid,
    row_version  integer NOT NULL DEFAULT 1,
    CONSTRAINT chk_category_soft_delete CHECK (
        (deleted_at IS NULL AND deleted_by IS NULL) OR
        (deleted_at IS NOT NULL AND deleted_by IS NOT NULL)
    )
);
CREATE UNIQUE INDEX uq_category_sibling_active
    ON inventory.category (company_id, COALESCE(parent_id, '00000000-0000-0000-0000-000000000000'::uuid), name)
    WHERE deleted_at IS NULL;
CREATE INDEX idx_category_company ON inventory.category (company_id) WHERE deleted_at IS NULL;
CREATE TRIGGER trg_category_touch BEFORE UPDATE ON inventory.category
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE inventory.category ENABLE ROW LEVEL SECURITY;
CREATE POLICY category_isolation ON inventory.category
    USING (company_id = current_setting('app.current_company_id')::uuid);

-- Parent rules: same company, no cycles. Adapted verbatim from 000055
-- (core.location → inventory.category; kind/merchant_id removed).
CREATE OR REPLACE FUNCTION inventory.trg_category_parent_check() RETURNS trigger AS $$
DECLARE
    p_company   uuid;
    cur         uuid;
    depth       integer := 0;
BEGIN
    IF NEW.parent_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT company_id INTO p_company
    FROM inventory.category WHERE id = NEW.parent_id AND deleted_at IS NULL;
    IF NOT FOUND OR p_company <> NEW.company_id THEN
        RAISE EXCEPTION 'parent category not found' USING ERRCODE = '23514';
    END IF;
    cur := NEW.parent_id;
    WHILE cur IS NOT NULL LOOP
        IF cur = NEW.id THEN
            RAISE EXCEPTION 'category cannot be its own ancestor' USING ERRCODE = '23514';
        END IF;
        depth := depth + 1;
        IF depth > 20 THEN
            RAISE EXCEPTION 'category tree is too deep' USING ERRCODE = '23514';
        END IF;
        SELECT parent_id INTO cur FROM inventory.category WHERE id = cur;
    END LOOP;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER trg_category_parent_check BEFORE INSERT OR UPDATE OF parent_id ON inventory.category
    FOR EACH ROW EXECUTE FUNCTION inventory.trg_category_parent_check();

-- Blok B — inventory.manufacturer
CREATE TABLE inventory.manufacturer (
    id           uuid PRIMARY KEY DEFAULT uuid_generate_v7(),
    company_id   uuid NOT NULL REFERENCES core.company(id),
    name         text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    created_by   uuid,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    updated_by   uuid,
    deleted_at   timestamptz,
    deleted_by   uuid,
    row_version  integer NOT NULL DEFAULT 1,
    CONSTRAINT chk_manufacturer_soft_delete CHECK (
        (deleted_at IS NULL AND deleted_by IS NULL) OR
        (deleted_at IS NOT NULL AND deleted_by IS NOT NULL)
    )
);
CREATE UNIQUE INDEX uq_manufacturer_company_name_active
    ON inventory.manufacturer (company_id, name) WHERE deleted_at IS NULL;
CREATE TRIGGER trg_manufacturer_touch BEFORE UPDATE ON inventory.manufacturer
    FOR EACH ROW EXECUTE FUNCTION trg_touch_row();
ALTER TABLE inventory.manufacturer ENABLE ROW LEVEL SECURITY;
CREATE POLICY manufacturer_isolation ON inventory.manufacturer
    USING (company_id = current_setting('app.current_company_id')::uuid);

-- Blok C — inventory.item kolom baru + backfill
ALTER TABLE inventory.item RENAME COLUMN manufacturer TO manufacturer_text;
ALTER TABLE inventory.item
    ADD COLUMN manufacturer_id  uuid REFERENCES inventory.manufacturer(id),
    ADD COLUMN category_id      uuid REFERENCES inventory.category(id),
    ADD COLUMN is_prescribable  boolean NOT NULL DEFAULT false,
    ADD COLUMN is_consumable    boolean NOT NULL DEFAULT false;
INSERT INTO inventory.manufacturer (company_id, name)
SELECT DISTINCT ON (i.company_id, btrim(i.manufacturer_text)) i.company_id, btrim(i.manufacturer_text)
  FROM inventory.item i
 WHERE i.manufacturer_text IS NOT NULL AND btrim(i.manufacturer_text) <> ''
 ORDER BY i.company_id, btrim(i.manufacturer_text);
UPDATE inventory.item i
   SET manufacturer_id = m.id
  FROM inventory.manufacturer m
 WHERE m.company_id = i.company_id AND m.name = btrim(i.manufacturer_text);
UPDATE inventory.item SET is_prescribable = true WHERE item_kind IN ('drug','vaccine');
UPDATE inventory.item SET is_consumable   = true WHERE item_kind IN ('material','medical_device','vaccine','general');
CREATE INDEX idx_item_category ON inventory.item (company_id, category_id) WHERE deleted_at IS NULL;

COMMIT;
