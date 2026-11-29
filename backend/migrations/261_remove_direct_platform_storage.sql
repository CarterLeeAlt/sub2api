-- 专属任务和缓存记录由运维先导出、清理；迁移只移除已停用能力的结构。
DO $$
DECLARE
    retired_table text;
    has_records boolean;
    invalid_ids text;
BEGIN
    -- 未删除的配置仍可被启用或复制；历史账单、审计和软删除记录保留。
    SELECT string_agg(id::text, ', ' ORDER BY id) INTO invalid_ids
    FROM (SELECT id FROM accounts WHERE deleted_at IS NULL
          AND platform NOT IN ('anthropic','openai','antigravity','grok','zhipu','deepseek')
          ORDER BY id LIMIT 20) invalid;
    IF invalid_ids IS NOT NULL THEN
        RAISE EXCEPTION 'Remove or migrate unsupported account configurations before upgrading; account IDs: %', invalid_ids;
    END IF;
    SELECT string_agg(id::text, ', ' ORDER BY id) INTO invalid_ids
    FROM (SELECT id FROM groups WHERE deleted_at IS NULL
          AND platform NOT IN ('anthropic','openai','antigravity','grok','zhipu','deepseek','composite')
          ORDER BY id LIMIT 20) invalid;
    IF invalid_ids IS NOT NULL THEN
        RAISE EXCEPTION 'Remove or migrate unsupported group configurations before upgrading; group IDs: %', invalid_ids;
    END IF;
    SELECT string_agg(id::text, ', ' ORDER BY id) INTO invalid_ids
    FROM (SELECT r.id FROM composite_model_routes r JOIN groups g ON g.id=r.group_id
          WHERE r.deleted_at IS NULL AND r.enabled AND g.deleted_at IS NULL
          AND r.target_platform NOT IN ('anthropic','openai','antigravity','grok','zhipu','deepseek')
          ORDER BY r.id LIMIT 20) invalid;
    IF invalid_ids IS NOT NULL THEN
        RAISE EXCEPTION 'Remove or migrate unsupported composite route configurations before upgrading; route IDs: %', invalid_ids;
    END IF;
    IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name='users' AND column_name='frozen_balance') THEN
        EXECUTE 'SELECT EXISTS (SELECT 1 FROM users WHERE frozen_balance <> 0)' INTO has_records;
        IF has_records THEN
            RAISE EXCEPTION 'Settle frozen balances before removing batch image storage';
        END IF;
    END IF;
    FOREACH retired_table IN ARRAY ARRAY['batch_image_events', 'batch_image_items', 'batch_image_jobs', 'gemini_cached_contents'] LOOP
        IF to_regclass(retired_table) IS NOT NULL THEN
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I)', retired_table) INTO has_records;
            IF has_records THEN
                RAISE EXCEPTION 'Export and clean % before removing direct platform storage', retired_table;
            END IF;
        END IF;
    END LOOP;
END $$;

DROP TABLE IF EXISTS batch_image_events;
DROP TABLE IF EXISTS batch_image_items;
DROP TABLE IF EXISTS batch_image_jobs;
DROP TABLE IF EXISTS gemini_cached_contents;

ALTER TABLE users DROP COLUMN IF EXISTS frozen_balance;

ALTER TABLE groups
    DROP COLUMN IF EXISTS allow_batch_image_generation,
    DROP COLUMN IF EXISTS batch_image_discount_multiplier,
    DROP COLUMN IF EXISTS batch_image_hold_multiplier;

ALTER TABLE channel_monitors
    DROP CONSTRAINT IF EXISTS channel_monitors_provider_check;
ALTER TABLE channel_monitors
    ADD CONSTRAINT channel_monitors_provider_check
    CHECK (provider IN ('openai', 'anthropic', 'grok', 'antigravity', 'zhipu', 'deepseek'));

ALTER TABLE channel_monitor_request_templates
    DROP CONSTRAINT IF EXISTS channel_monitor_request_templates_provider_check;
ALTER TABLE channel_monitor_request_templates
    ADD CONSTRAINT channel_monitor_request_templates_provider_check
    CHECK (provider IN ('openai', 'anthropic', 'grok', 'antigravity', 'zhipu', 'deepseek'));
