-- server/internal/repository/schema.sql · Dandelion 数据模型（幂等，可重复执行）
-- 职责：建立 team / solo 两个业务分区（各一套 projects / builds / audit_logs），
--       以及全局表 users / roles / people / teams / system_settings 与索引；
--       由 //go:embed 打进二进制，进程启动时幂等执行。
-- 输入：无参数；输出：两个 schema、六张分区业务表、全局表与索引、团队分区一行默认项目。
-- 边界：environment 只 NOT NULL 不加 CHECK（枚举唯一来源是 api/openapi.yaml）；
--       三个 URL 字段由服务端按 id 派生，绝不入库，换域名时不需刷数据；
--       system_settings 只允许一行（id 恒为 1），避免"多份配置谁是真相"；
--       容器部署时同一份文件也挂给 PG initdb，保证 DB 就绪即有表。
--
-- 为什么这样分区：单人模式与团队模式写下的不是同一批事实，物理分表后
-- 「单人只看自己」不再依赖每条 SQL 都记得加 owner 条件，越权在表边界上就不可能发生。
-- 账号 / 角色 / 人员 / 团队 / 平台配置是跨模式的全局事实（登录发生在选模式之前），
-- 因此留在 public，不参与分区。
--
-- 部署约束：本文件必须由应用自己的数据库账号执行（正常路径就是进程启动时的 EnsureSchema）。
-- 表与 schema 的属主决定访问权，以别的账号手工跑一遍会造出应用连不上的分区。

-- ---------------------------------------------------------------------------
-- 一 · 分区骨架
-- ---------------------------------------------------------------------------
CREATE SCHEMA IF NOT EXISTS team;
CREATE SCHEMA IF NOT EXISTS solo;

-- 存量库迁移：三张业务表原本在 public，整体迁入 team。
-- 外键引用的是表 OID，SET SCHEMA 不会打断 project_members → projects 这类引用；
-- 表拥有的索引、约束与自增序列会随表一起搬迁。
DO $$
DECLARE
  t TEXT;
BEGIN
  FOREACH t IN ARRAY ARRAY['projects', 'builds', 'audit_logs'] LOOP
    IF to_regclass('public.' || t) IS NOT NULL AND to_regclass('team.' || t) IS NULL THEN
      EXECUTE format('ALTER TABLE public.%I SET SCHEMA team', t);
    END IF;
  END LOOP;
END $$;

-- ---------------------------------------------------------------------------
-- 二 · 两个分区共用的业务表结构
-- 同一段 DDL 循环执行两遍：结构只写一次，team 与 solo 永远不会漂移。
-- solo.projects.role_key 恒为空——单人模式没有角色；保留该列是为了两套表同构，
-- 仓储层才能共用同一份 SQL，而不必为"少一列"写两套查询。
-- ---------------------------------------------------------------------------
DO $$
DECLARE
  s TEXT;
BEGIN
  FOREACH s IN ARRAY ARRAY['team', 'solo'] LOOP
    -- 项目：业务数据的一级归属。key 是 URL 段（/p/{key}/...），创建后不可改。
    -- owner_user_id 记录创建者：单人分区依赖它隔离彼此的空间。
    EXECUTE format($ddl$
      CREATE TABLE IF NOT EXISTS %1$I.projects (
        id            UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
        key           TEXT        NOT NULL,
        name          TEXT        NOT NULL,
        description   TEXT        NOT NULL DEFAULT '',
        repo_url      TEXT        NOT NULL DEFAULT '',
        icon_url      TEXT        NOT NULL DEFAULT '',
        role_key      TEXT,
        owner_user_id TEXT        NOT NULL DEFAULT '',
        created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
      )
    $ddl$, s);

    -- 应用包：文件本体在 storage，这里只存元数据与相对路径。
    EXECUTE format($ddl$
      CREATE TABLE IF NOT EXISTS %1$I.builds (
        id                 UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
        project_id         UUID        NOT NULL REFERENCES %1$I.projects(id),
        environment        TEXT        NOT NULL,
        platform           TEXT        NOT NULL,
        app_name           TEXT        NOT NULL,
        package_id         TEXT        NOT NULL DEFAULT '',
        version            TEXT        NOT NULL DEFAULT '',
        build_number       TEXT        NOT NULL DEFAULT '',
        changelog          TEXT        NOT NULL DEFAULT '',
        original_file_name TEXT        NOT NULL,
        file_size          BIGINT      NOT NULL,
        file_ext           TEXT        NOT NULL,
        relative_path      TEXT        NOT NULL,
        meta_source        TEXT        NOT NULL DEFAULT 'fallback',
        download_count     BIGINT      NOT NULL DEFAULT 0,
        owner_user_id      TEXT        NOT NULL DEFAULT 'system',
        created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
      )
    $ddl$, s);

    -- 一包一份分享授权：分区与包外键固定范围，删除包时一起移除；不存登录凭据。
    EXECUTE format($ddl$
      CREATE TABLE IF NOT EXISTS %1$I.build_shares (
        id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
        build_id   UUID NOT NULL UNIQUE REFERENCES %1$I.builds(id) ON DELETE CASCADE,
        revision   BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
        expires_at TIMESTAMPTZ,
        revoked_at TIMESTAMPTZ
      )
    $ddl$, s);
    -- 存量包原先已经公开；迁移后换成需要分享凭证的地址，重复启动不重置授权。
    EXECUTE format('INSERT INTO %1$I.build_shares (build_id) SELECT id FROM %1$I.builds ON CONFLICT (build_id) DO NOTHING', s);

    -- 审计日志：只读，任何人不可改不可删。actor_name 冗余存姓名，
    -- 账号改名或被禁用后历史日志仍可读；detail 存 JSONB，展示时再格式化。
    EXECUTE format($ddl$
      CREATE TABLE IF NOT EXISTS %1$I.audit_logs (
        id          BIGSERIAL   PRIMARY KEY,
        created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
        actor_id    UUID,
        actor_name  TEXT        NOT NULL,
        action      TEXT        NOT NULL,
        object_type TEXT        NOT NULL,
        object_id   TEXT        NOT NULL DEFAULT '',
        result      TEXT        NOT NULL,
        detail      JSONB       NOT NULL DEFAULT '{}'::jsonb,
        ip          TEXT        NOT NULL DEFAULT ''
      )
    $ddl$, s);
  END LOOP;
END $$;

-- 存量库补列：迁移过来的 team 表可能缺后加的列；新建的 solo 表已有，这里是空操作。
-- 必须在建索引之前跑完，否则索引会引用尚不存在的列。
DO $$
DECLARE
  s TEXT;
BEGIN
  FOREACH s IN ARRAY ARRAY['team', 'solo'] LOOP
    EXECUTE format($q$ALTER TABLE %I.projects ADD COLUMN IF NOT EXISTS repo_url TEXT NOT NULL DEFAULT ''$q$, s);
    EXECUTE format($q$ALTER TABLE %I.projects ADD COLUMN IF NOT EXISTS icon_url TEXT NOT NULL DEFAULT ''$q$, s);
    EXECUTE format('ALTER TABLE %I.projects ADD COLUMN IF NOT EXISTS role_key TEXT', s);
    EXECUTE format($q$ALTER TABLE %I.projects ADD COLUMN IF NOT EXISTS owner_user_id TEXT NOT NULL DEFAULT ''$q$, s);
    EXECUTE format($q$ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS owner_user_id TEXT NOT NULL DEFAULT 'system'$q$, s);
  END LOOP;
END $$;

-- 存储治理字段：让版本淘汰可计算、可干预、可追溯。
--
-- 为什么需要它们：原先只有 r2_key 一个字段，只知道"有没有对象名"，
-- 不知道同步是否成功、对象多大、是否允许淘汰、多久没被下载——
-- 缺少这些信息就无法安全地决定该删哪个版本。
--
-- 全部带默认值：存量包可原地升级，无需回填脚本；
-- r2_bytes 由 Worker 首次扫描补齐，默认 0 表示"未统计"，不计入预算。
DO $$
DECLARE
  s TEXT;
BEGIN
  FOREACH s IN ARRAY ARRAY['team', 'solo'] LOOP
    -- 对象同步状态：pending 待同步 / synced 已同步 / failed 同步失败 / local_only 仅本机。
    EXECUTE format($q$ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS r2_state TEXT NOT NULL DEFAULT 'pending'$q$, s);
    EXECUTE format('ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS r2_synced_at TIMESTAMPTZ', s);
    -- R2 上对象的真实字节数，预算计算与用量统计的唯一依据。
    EXECUTE format('ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS r2_bytes BIGINT NOT NULL DEFAULT 0', s);
    -- 固定标记：空串表示可淘汰；manual 为人工钉住，永不进入淘汰候选。
    EXECUTE format($q$ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS pin_kind TEXT NOT NULL DEFAULT ''$q$, s);
    EXECUTE format('ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS pinned_at TIMESTAMPTZ', s);
    EXECUTE format($q$ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS pinned_by TEXT NOT NULL DEFAULT ''$q$, s);
    -- 最近下载时间：额度紧张时优先淘汰"没人下载的旧包"，比纯按时间更贴近实际价值。
    EXECUTE format('ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS last_accessed_at TIMESTAMPTZ', s);
    -- 本机留底状态：absent 无副本 / pulling 拉取中 / present 已归档 / failed 失败。
    -- 与 r2_state 分开记：一个包可以"R2 有、本机没有"（直传刚完成），
    -- 也可以"本机有、R2 已淘汰"（空间回收后留底仍在），两者互不决定。
    --
    -- 默认 absent 而不是按 r2_key 推断：r2_key 与"本机有没有文件"并非一一对应
    -- （普通上传的包也可能早已镜像到 R2，直传包则从未落过盘），
    -- 而 SQL 看不到文件系统。真实值由巡检核对文件后修正。
    EXECUTE format($q$ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS local_state TEXT NOT NULL DEFAULT 'absent'$q$, s);
    -- 拉取开始时刻：用来回收「卡在 pulling」的包。
    -- pulling 是中间态，进程若在下载中途被杀（部署重启、崩溃），状态会永远停在 pulling，
    -- 而巡检原先只捞 absent/failed，这些包再也不会被重试（实测卡过 18 小时）。
    EXECUTE format('ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS local_pulling_at TIMESTAMPTZ', s);
    -- 已下载字节数：让前端能显示「下载到本机」的实时进度。
    -- 存数据库而不是只放内存：管理员切换菜单再切回来、或换一个标签页，
    -- 进度都该继续显示，内存态在页面卸载后就没了。
    EXECUTE format('ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS local_pulled_bytes BIGINT NOT NULL DEFAULT 0', s);
    -- 拉回失败原因：失败时卡片要显示可读的红字提示，
    -- 而不只是一个红色图标——"为什么没下载成功"是管理员唯一能据此行动的信息。
    EXECUTE format($q$ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS local_error TEXT NOT NULL DEFAULT ''$q$, s);
    -- 有 r2_key 说明对象已上传成功，状态随之收敛，避免 Worker 反复重试。
    -- 必须排在字节回填之前：回填只认 synced，这些包应先被认作 synced 才拿得到估值。
    EXECUTE format($q$
      UPDATE %I.builds SET r2_state = 'synced'
      WHERE r2_key IS NOT NULL AND r2_key <> '' AND r2_state = 'pending'
    $q$, s);
    -- 存量回填：已有 r2_key 的包，其对象就在桶里，用 file_size 作为占用估值为起点。
    -- 只填 r2_bytes=0 的行，重复执行不会覆盖 Worker 后续测得的精确值。
    --
    -- 为什么必须带 r2_state='synced'：淘汰（MarkEvicted）为了支持重推会保留 r2_key，
    -- 同时把 r2_bytes 清零；而本段每次启动都会执行。若只按「有 key」回填，
    -- 每重启一次就把已淘汰的包的字节数填回来，用量只增不减
    -- （线上一度 86 条 evicted 被填回 16.5GB，容量条常显「已超出配额」）。
    EXECUTE format($q$
      UPDATE %I.builds SET r2_bytes = file_size
      WHERE r2_state = 'synced' AND r2_key IS NOT NULL AND r2_key <> '' AND r2_bytes = 0
    $q$, s);
    -- 不变量兜底：「非 synced 不占 R2 预算」——evicted/pending/failed 的 r2_bytes 应恒为 0。
    -- 历史数据与上一版不带状态条件的回填都曾把它填上，这里每次启动幂等归零，
    -- 让升级重启就能自动修复存量，无需人工执行 SQL。
    EXECUTE format($q$
      UPDATE %I.builds SET r2_bytes = 0
      WHERE r2_state <> 'synced' AND r2_bytes <> 0
    $q$, s);
  END LOOP;
END $$;

-- 索引按查询形态建，两个 schema 各自持有一份同名索引。
DO $$
DECLARE
  s TEXT;
BEGIN
  FOREACH s IN ARRAY ARRAY['team', 'solo'] LOOP
    -- 单人项目管理按创建者列出，索引与查询条件同序。
    EXECUTE format(
      'CREATE INDEX IF NOT EXISTS idx_projects_owner ON %I.projects (owner_user_id, created_at)', s);
    -- 列表查询永远带 project_id。
    EXECUTE format($q$
      CREATE INDEX IF NOT EXISTS idx_builds_project_env_platform_created
        ON %1$I.builds (project_id, environment, platform, created_at DESC)
    $q$, s);
    EXECUTE format(
      'CREATE INDEX IF NOT EXISTS idx_builds_owner ON %I.builds (owner_user_id, created_at DESC)', s);
    EXECUTE format('CREATE INDEX IF NOT EXISTS idx_audit_logs_created ON %1$I.audit_logs (created_at DESC)', s);
    EXECUTE format('CREATE INDEX IF NOT EXISTS idx_audit_logs_action ON %1$I.audit_logs (action, created_at DESC)', s);
    EXECUTE format('CREATE INDEX IF NOT EXISTS idx_audit_logs_actor ON %1$I.audit_logs (actor_name, created_at DESC)', s);
  END LOOP;
END $$;

-- ---------------------------------------------------------------------------
-- 三 · 分区各自的唯一性
-- 团队项目 key 的全局唯一索引这里先删掉，改成「公司内唯一」。
-- 新索引必须在 tenant_id 列存在之后才能建（见本文档下方"项目两张分区表同构加列"之后），
-- 因为这段 DDL 执行时 tenant_id 还没加。
--
-- 为什么改：key 是项目短名（mall / web / default），两家公司各有一个 mall 完全正常，
-- 全平台唯一会让第二家建项目时直接撞库。
-- URL 段 /p/{key} 仍然能唯一定位：FindByKey 始终带 scope（公司 + 团队边界），
-- 同一个 key 在不同公司解析出各自的项目。代价是 URL 本身不再全局唯一，
-- 但那本来就不该是它的职责——归属由登录身份决定，不由 URL 决定。
--
-- 单人项目的 key 只需在本人空间内唯一：两个人各自拥有一个 "app" 互不冲突。
-- ---------------------------------------------------------------------------
DROP INDEX IF EXISTS projects_key_key;
-- 老库里它是唯一约束（contype='u'）而不是独立索引，DROP INDEX 对它无效，必须同时清约束。
-- 两种形态都处理，保证新老库都能收敛。
ALTER TABLE team.projects DROP CONSTRAINT IF EXISTS projects_key_key;
CREATE UNIQUE INDEX IF NOT EXISTS projects_owner_key ON solo.projects (owner_user_id, key);

-- 团队分区的默认项目：项目化之前的存量包都归到这里；单人分区不播种，由本人自建。
-- 注意这里还不能引用 tenant_id（那座列在本段之后才加），所以只按 key 判重。
-- 默认项目全平台只有一个、且属于默认公司，因此在 key 上的判重是充分的。
INSERT INTO team.projects (key, name, description)
SELECT 'default', '默认项目', '项目化迁移时生成的默认项目'
WHERE NOT EXISTS (SELECT 1 FROM team.projects WHERE key = 'default');

-- ---------------------------------------------------------------------------
-- 四 · 全局表（跨模式共享的事实）
-- ---------------------------------------------------------------------------

-- 公司：数据隔离的最高边界。name / code 都唯一（code 用于 API Key 归属与界面展示）。
-- 必须建在 users 之前：users.tenant_id 是它的外键。
-- 一个公司对应一个平台管理员账号，两者在 P2 的创建流程里原子地建立。
CREATE TABLE IF NOT EXISTS tenants (
  id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
  name       TEXT        NOT NULL UNIQUE,
  code       TEXT        NOT NULL UNIQUE,
  status     TEXT        NOT NULL DEFAULT 'active',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- system_settings：平台集成配置（Webhook + 外部 API Key），按公司一行。
-- tenant_id 为空的那一行是「平台兜底配置」：存量全局 Key 就是这一行，
-- 用它上传时按项目归属推导公司，行为与改造前一致，现有 CI 不会中断。
--
-- 为什么去掉 id=1 的单例约束：一家公司一份配置是隔离的前提，
-- 否则 A 公司改 Webhook 会改掉所有人的回调地址（改造前的真实缺陷）。
-- webhook_fields 用 TEXT 存 JSON 数组：不依赖驱动的 text[] 扫描实现，
-- 读写统一走 encoding/json，与 contract.WebhookFields 的校验集合天然同构。
CREATE TABLE IF NOT EXISTS system_settings (
  id              INTEGER     GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
  tenant_id       UUID        REFERENCES tenants(id),
  webhook_enabled BOOLEAN     NOT NULL DEFAULT false,
  webhook_provider TEXT       NOT NULL DEFAULT 'generic' CHECK (webhook_provider IN ('generic', 'feishu')),
  webhook_url     TEXT        NOT NULL DEFAULT '',
  webhook_secret  TEXT        NOT NULL DEFAULT '',
  webhook_fields  TEXT        NOT NULL
                  DEFAULT '["appName","version","buildNumber","environment","platform","downloadPageUrl"]',
  -- api_key 存 SHA-256 十六进制摘要，不存明文。
  -- 明文只在「轮换」响应的那一次出现，之后无法从库里还原——
  -- 数据库泄露不等于 Key 泄露，这是 Key 类凭据的最低要求。
  api_key         TEXT        NOT NULL,
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 存量库升级：原表是 SMALLINT 单例（id=1 且 CHECK(id=1)），改成每公司一行。
-- 全部幂等，可反复执行（schema.sql 每次启动都会跑）。
ALTER TABLE system_settings DROP CONSTRAINT IF EXISTS system_settings_id_check;
ALTER TABLE system_settings ADD COLUMN IF NOT EXISTS tenant_id UUID REFERENCES tenants(id);
ALTER TABLE system_settings ADD COLUMN IF NOT EXISTS webhook_provider TEXT NOT NULL DEFAULT 'generic'
  CHECK (webhook_provider IN ('generic', 'feishu'));
ALTER TABLE system_settings ALTER COLUMN id TYPE INTEGER;
DO $$
BEGIN
  -- identity 列不能 DROP DEFAULT（会报 "is an identity column"），因此整段按"是否已是 identity"分流：
  --   · 不是 identity → 先清掉旧的 SMALLINT 默认值，再改成 identity；
  --   · 已是 identity → 什么都不做（重复启动的常态）。
  IF NOT EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_name = 'system_settings' AND column_name = 'id' AND is_identity = 'YES'
  ) THEN
    ALTER TABLE system_settings ALTER COLUMN id DROP DEFAULT;
    ALTER TABLE system_settings ALTER COLUMN id ADD GENERATED BY DEFAULT AS IDENTITY;
  END IF;
END $$;

-- 每公司至多一行；平台兜底行（tenant_id 为空）全表至多一行。
CREATE UNIQUE INDEX IF NOT EXISTS idx_settings_one_per_tenant
  ON system_settings (tenant_id) WHERE tenant_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_settings_platform_fallback
  ON system_settings ((true)) WHERE tenant_id IS NULL;
-- API Key 反查归属走唯一索引：外部上传每次请求都要按 Key 找公司，不能全表扫。
-- 唯一约束同时保证一把 Key 不会对应两家公司（否则包会落到哪家就不确定了）。
--
-- 必须是**部分索引**，排除空串：
-- 空串代表"这家公司还没配 Key"，每家公司都可以处于这个状态；
-- 若把它也纳入唯一约束，全平台只能有一家公司没配 Key——
-- 第二家公司的 EnsureRow 会撞索引，让设置页直接 500（真实踩到）。
-- 非空摘要仍然唯一，反查语义不变。
DROP INDEX IF EXISTS idx_settings_api_key;
CREATE UNIQUE INDEX idx_settings_api_key
  ON system_settings (api_key) WHERE api_key <> '';

-- 把存量明文 Key 迁移成 SHA-256 摘要。
--
-- 迁移不会让现有 CI 断掉：调用方仍然发原来的明文，服务端对「收到的值」算同样的 SHA-256
-- 再与库里比对，结果一致。也就是说 —— 用户手里那把 Key 完全不变，只是库里不再存明文。
--
-- 判据用长度而不是「是否含非十六进制字符」：明文是 32 位、摘要固定 64 位。
-- 幂等：已经是 64 位的行不会被二次哈希（否则第二次启动就会把所有 Key 弄失效）。
--
-- 必须排除空串：空串是「这家公司还没配 Key」的标记，不是一把待哈希的明文。
-- 若把它哈希，得到的是空串的固定摘要 e3b0c442...，而每家未配置的公司都会得到同一个值，
-- 撞上 api_key 唯一索引导致启动失败（真实踩到：世界第二家公司空串撞了已存在的 e3b0c442...）。
UPDATE system_settings SET api_key = encode(sha256(api_key::bytea), 'hex')
WHERE length(api_key) <> 64 AND api_key <> '';

-- 播种平台兜底行：只在还没有兜底配置时插入，已有则原样保留（含存量 Key）。
-- 显式指定 id=1：改 identity 后序列还没推进，直接 INSERT 会生成 id=1 撞上存量行。
INSERT INTO system_settings (id, tenant_id, api_key)
SELECT 1, NULL, replace(gen_random_uuid()::text, '-', '')
WHERE NOT EXISTS (SELECT 1 FROM system_settings WHERE tenant_id IS NULL)
ON CONFLICT (id) DO NOTHING;

-- 把 identity 序列推到当前最大值之后：存量行（id=1）是改造前就有的，
-- 序列却从 1 开始，不重置的话第一次 INSERT 就会撞主键（真实踩到的坑）。
SELECT setval(
  pg_get_serial_sequence('system_settings', 'id'),
  GREATEST((SELECT coalesce(max(id), 0) FROM system_settings), 1)
);

-- roles / role_permissions：角色与权限点。权限点目录的唯一来源是 contract.Permissions，
-- 这里只存"角色拥有哪些"。
--
-- **内置角色每家公司各持一份独立副本**（tenant_id = 该公司，is_builtin = true）：
-- 它只是"新公司开张时送的默认模板"，之后改它只影响本公司。若做成一份全局共享行，
-- 甲公司的管理员改 developer 就会改掉乙公司的同名角色——那是越权。
-- 播种在 service/role（建公司时 SeedForTenant、启动时 EnsureBuiltin 全量补齐）。
--
-- **角色里没有「超级管理员」和「平台管理员」**：它们是账号身份
-- （users.is_super_admin / users.account_level），不在这张表里。
CREATE TABLE IF NOT EXISTS roles (
  id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
  -- key 只在本公司内唯一（见下方 idx_roles_tenant_key）；内置角色也归属本公司，
  -- 因此同公司内 developer 与自定义 developer 互斥，跨公司可重名。
  --
  -- 建表时**不能**写 UNIQUE：roles.key 曾是 people/projects 的外键目标，
  -- 老库里那两个外键还挂着，删约束会被依赖挡住。旧约束的清理放在 people /
  -- team.projects 两段里（那里先删外键，再删本约束）。
  key         TEXT        NOT NULL,
  name        TEXT        NOT NULL,
  description TEXT        NOT NULL DEFAULT '',
  is_builtin  BOOLEAN     NOT NULL DEFAULT false,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS role_permissions (
  role_id    UUID NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
  permission TEXT NOT NULL,
  PRIMARY KEY (role_id, permission)
);

-- 一次性迁移的完成标记：仅记录"这次数据搬迁做过了"，不参与业务。
-- 为什么需要表而不是常量：迁移结果必须持久化到数据库，
-- 否则每次启动都会重跑，把管理员后来手工改的菜单授权冲掉。
CREATE TABLE IF NOT EXISTS schema_migrations (
  name       TEXT PRIMARY KEY,
  applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- role_menus：角色可见的菜单。与 role_permissions 完全对称——
-- 前者决定"能看哪些页面"，后者决定"能做哪些操作"。
--
-- 授权按角色存储，角色按 tenant_id 隔离，因此每家公司的菜单配置天然独立：
-- 甲公司的 developer 授权了审计日志，不会影响乙公司的 developer。
-- menu_key 用页面路径（如 /overview），与前端路由和 contract.Menus 一一对应，
-- 不需要额外维护一套 id ↔ 路径映射。
CREATE TABLE IF NOT EXISTS role_menus (
  role_id   UUID NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
  menu_key  TEXT NOT NULL,
  PRIMARY KEY (role_id, menu_key)
);

-- 权限点目录的存量对齐由 service/role 在启动时完成（与菜单授权同一机制），
-- 不在这里硬编码"要删哪些"：role.read/write 曾被收归超管、现已重新开放，
-- 写死清理会在每次启动时把管理员刚配好的权限删掉（真实踩到）。

-- 说明：内置角色的默认权限点由 service/role 的 builtinRoles 定义在播种时写入，
-- 不需要在这里逐条回填。历史上有两条回填（guest 的 directory.read、developer 的
-- build.delete）是基于"内置角色全局共享一份"的旧模型，已随每公司独立副本一起移除。

-- people：人员档案。username 为空表示"只在通讯录里，不能登录"。
-- 一个人只挂一个角色（权限取单一集合，避免"多角色取并集"的歧义）。
CREATE TABLE IF NOT EXISTS people (
  id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
  name       TEXT        NOT NULL,
  -- username 不再全局唯一：见下方 idx_people_tenant_username。
  -- 两家公司各有一个 zhangsan 是完全正常的，全局唯一会让第二家建不了人。
  username   TEXT,
  email      TEXT        NOT NULL DEFAULT '',
  phone      TEXT        NOT NULL DEFAULT '',
  title      TEXT        NOT NULL DEFAULT '',
  -- 仅供下方存量迁移使用；roles.key 已非全局唯一，新库不能再向它建外键。
  role_key   TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 存量库去掉 people.username 的全局唯一约束，改为「公司内唯一」。
-- 注意 users.username 仍然全局唯一——那是登录标识，必须全局唯一，
-- 否则按用户名登录会随机命中另一个账号。两者是不同的语义，不能一起改。
--
-- 新索引要等 tenant_id 列加上之后才能建（见下方"团队 / 人员 / 角色归属公司"那段）。
ALTER TABLE people DROP CONSTRAINT IF EXISTS people_username_key;
DROP INDEX IF EXISTS people_username_key;

-- 存量库补列：早期 people 表没有 role_key，缺了外键就补一个。
ALTER TABLE people ADD COLUMN IF NOT EXISTS role_key TEXT;

-- 角色关联改为按 roles.id（UUID）而不是 roles.key（文本）。
--
-- 为什么：key 是给人看的业务标识（devops / tester），本该允许两家公司各有一个 devops；
-- 但它当时是外键的目标，只能全平台唯一，于是被迫用「公司 UUID 前 8 位前缀」绕过——
-- 那是权宜之计，用户看到的角色标识变成 a1b2c3d4-devops。
-- 改引用主键之后，key 就只是本公司的展示字段，可以放心地公司内唯一。
--
-- 顺序：先加 role_id 并回填（此时 role_key 还在，可用来对照），再换外键、删旧列。
ALTER TABLE people ADD COLUMN IF NOT EXISTS role_id UUID REFERENCES roles(id) ON DELETE SET NULL;

-- 回填：把已有的 role_key 翻成对应的 roles.id。
-- 只在 role_id 为空时填，保证幂等（重复启动不会覆盖后续的选择）。
UPDATE people p SET role_id = r.id
FROM roles r
WHERE p.role_id IS NULL AND p.role_key IS NOT NULL AND p.role_key <> '' AND r.key = p.role_key;

-- 旧外键与旧列一起清掉：role_key 若保留会变成"第二份真相"，
-- 一旦写入路径漏了同步就会与 role_id 不一致，反而制造 bug。
ALTER TABLE people DROP CONSTRAINT IF EXISTS people_role_fk;
ALTER TABLE people DROP COLUMN IF EXISTS role_key;

CREATE TABLE IF NOT EXISTS teams (
  id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
  name        TEXT        NOT NULL,
  description TEXT        NOT NULL DEFAULT '',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- users：账号（替代"环境变量单账号"）。密码只存 PBKDF2-HMAC-SHA256 派生值；
-- token_version 自增即让该账号已发出的令牌全部失效（强制下线，无需会话表）；
-- person_id 可空：账号可以先建，之后再绑定人员档案。
-- mode 是账号归属的模式：它决定这行账号属于哪套业务数据，也是账号管理的筛选维度
-- （超管在单人模式下只看到并只能删单人模式的账号）。账号是登录的前提、登录时还没选模式，
-- 所以 users 留在 public，只用 mode 列标注归属，不参与物理分区。
CREATE TABLE IF NOT EXISTS users (
  id             UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
  username       TEXT        UNIQUE NOT NULL,
  password_hash  TEXT        NOT NULL,
  mode           TEXT        NOT NULL DEFAULT 'team',
  person_id      UUID        REFERENCES people(id) ON DELETE SET NULL,
  is_super_admin BOOLEAN     NOT NULL DEFAULT false,
  status         TEXT        NOT NULL DEFAULT 'active',
  token_version  INT         NOT NULL DEFAULT 1,
  last_login_at  TIMESTAMPTZ,
  last_login_ip  TEXT        NOT NULL DEFAULT '',
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 存量库补列：老账号都是团队账号，DEFAULT 'team' 让历史数据自动归位。
ALTER TABLE users ADD COLUMN IF NOT EXISTS mode TEXT NOT NULL DEFAULT 'team';

-- 账号管理按「模式 + 创建时间」列出，索引与查询条件同序。
CREATE INDEX IF NOT EXISTS idx_users_mode_created ON users (mode, created_at);
CREATE INDEX IF NOT EXISTS idx_users_person ON users (person_id);

-- ---------------------------------------------------------------------------
-- 四·补 · 多公司租户化（P0 身份地基）
-- 所有新列用 ADD COLUMN IF NOT EXISTS，索引用 IF NOT EXISTS，约束用 DO 包裹，
-- 于是全新库、存量库、以及"上次执行到一半"的库跑完这段都收敛到同一结构。
-- 这里只落结构，不做存量数据回填——回填属于 P6 迁移，P0 不碰业务数据。
-- ---------------------------------------------------------------------------

-- 账号：身份层级 + 公司归属。is_super_admin 过渡期保留，不删除。
ALTER TABLE users ADD COLUMN IF NOT EXISTS tenant_id UUID REFERENCES tenants(id);
ALTER TABLE users ADD COLUMN IF NOT EXISTS account_level TEXT NOT NULL DEFAULT 'member';

-- 每家公司至多一个 active 平台管理员：部分唯一索引，停用后可再建新的。
-- status 是 users 的既有列，因此这里不需要再补列。
CREATE UNIQUE INDEX IF NOT EXISTS idx_users_one_platform_admin
  ON users (tenant_id) WHERE account_level = 'platform_admin' AND status = 'active';

-- 身份层级四级枚举约束，挡住 account_level 的脏值。
-- pg_constraint 里按名字判存在：ALTER TABLE ... ADD CONSTRAINT 没有 IF NOT EXISTS。
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'users_account_level_check') THEN
    ALTER TABLE users ADD CONSTRAINT users_account_level_check
      CHECK (account_level IN ('super_admin','platform_admin','team_admin','member'));
  END IF;
END $$;

-- 团队 / 人员 / 角色归属公司。一个人只属于一个公司，可关联多个团队。
ALTER TABLE teams ADD COLUMN IF NOT EXISTS tenant_id UUID REFERENCES tenants(id);
CREATE INDEX IF NOT EXISTS idx_teams_tenant ON teams (tenant_id);
ALTER TABLE people ADD COLUMN IF NOT EXISTS tenant_id UUID REFERENCES tenants(id);
CREATE INDEX IF NOT EXISTS idx_people_tenant ON people (tenant_id);
-- 人员登录名的公司内唯一索引：必须在加完 tenant_id 之后建。
-- 条件 username IS NOT NULL AND <> ''：允许任意多个「没填登录名」的人员。
-- coalesce 把 tenant_id 为空的存量档案归到同一个"无公司"分组，保证它们之间仍不重名。
CREATE UNIQUE INDEX IF NOT EXISTS idx_people_tenant_username
  ON people (coalesce(tenant_id, '00000000-0000-0000-0000-000000000000'::uuid), username)
  WHERE username IS NOT NULL AND username <> '';
-- roles.tenant_id 为空表示平台内置（所有公司可见），非空表示公司自定义。
ALTER TABLE roles ADD COLUMN IF NOT EXISTS tenant_id UUID REFERENCES tenants(id);
CREATE INDEX IF NOT EXISTS idx_roles_tenant ON roles (tenant_id);
-- 角色标识的公司内唯一索引：必须在加完 tenant_id 之后建。
-- 内置角色的菜单授权由 service/role.EnsureBuiltin 在启动时补齐，
-- 不在这里硬编码菜单清单——那份清单必须与 contract.Menus 同源，
-- 写进 SQL 就会出现两份随时可能漂移的定义（真实踩过：加菜单时漏改这里）。

-- coalesce 把内置角色（tenant_id 为空）归到同一个"平台"分组，
-- 保证 5 个内置角色之间仍然互不重名（否则可能出现两个 developer）。
CREATE UNIQUE INDEX IF NOT EXISTS idx_roles_tenant_key
  ON roles (coalesce(tenant_id, '00000000-0000-0000-0000-000000000000'::uuid), key);

-- 项目两张分区表同构加列：solo 分区恒为 NULL——单人数据不参与公司隔离，
-- 保留同构列只是让仓储能共用同一份 SQL。
DO $$
DECLARE
  s TEXT;
BEGIN
  FOREACH s IN ARRAY ARRAY['team', 'solo'] LOOP
    EXECUTE format($q$
      ALTER TABLE %I.projects ADD COLUMN IF NOT EXISTS tenant_id UUID REFERENCES tenants(id)
    $q$, s);
    EXECUTE format('CREATE INDEX IF NOT EXISTS idx_projects_tenant ON %I.projects (tenant_id)', s);
  END LOOP;
END $$;

-- 团队项目 key 的公司内唯一索引：必须在上面这段加完 tenant_id 之后建。
-- coalesce 把 tenant_id 为空的存量项目归到同一个"无公司"分组，
-- 保证它们之间仍互不重名（P1 回填前的旧数据都在默认公司下，实际不会撞）。
CREATE UNIQUE INDEX IF NOT EXISTS idx_team_projects_tenant_key
  ON team.projects (coalesce(tenant_id, '00000000-0000-0000-0000-000000000000'::uuid), key);

-- 审计日志的归属维度：两个分区都加，而不是只给团队分区。
--
-- 为什么单人分区也要：审计写入只有一份 INSERT，列名写死包含 tenant_id
-- （见 repository/audit），只给 team 加列会让单人模式的每一次审计都报
-- 42703「column tenant_id does not exist」——实测日志里每次建项目/传包都在失败，
-- 而业务请求照常成功，所以不易被发现。单人分区这一列必然为空，
-- 但两套表同构比省一列更重要：同构才能共用一份 SQL。
-- team_id 不加外键——日志的归属是"当时"的事实，团队删除后历史仍要可读。
DO $$
DECLARE
  s TEXT;
BEGIN
  FOREACH s IN ARRAY ARRAY['team', 'solo'] LOOP
    EXECUTE format('ALTER TABLE %I.audit_logs ADD COLUMN IF NOT EXISTS tenant_id UUID', s);
    EXECUTE format('ALTER TABLE %I.audit_logs ADD COLUMN IF NOT EXISTS team_id UUID', s);
    EXECUTE format('CREATE INDEX IF NOT EXISTS idx_%I_audit_tenant ON %I.audit_logs (tenant_id, created_at DESC)', s, s);
  END LOOP;
END $$;

-- ---------------------------------------------------------------------------
-- 五 · 项目协作关系：只属于团队分区
-- 单人空间没有"成员"与"项目角色"，所以这两张关联表不参与分区；
-- 外键显式指向 team.projects——团队项目被删除时会级联清理，不留悬挂关系。
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS project_members (
  project_id UUID NOT NULL REFERENCES team.projects(id) ON DELETE CASCADE,
  person_id  UUID NOT NULL REFERENCES people(id) ON DELETE CASCADE,
  PRIMARY KEY (project_id, person_id)
);

CREATE INDEX IF NOT EXISTS idx_project_members_person ON project_members (person_id);

CREATE TABLE IF NOT EXISTS team_projects (
  team_id    UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  project_id UUID NOT NULL REFERENCES team.projects(id) ON DELETE CASCADE,
  PRIMARY KEY (team_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_team_projects_project ON team_projects (project_id);

CREATE TABLE IF NOT EXISTS team_members (
  team_id   UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  person_id UUID NOT NULL REFERENCES people(id) ON DELETE CASCADE,
  PRIMARY KEY (team_id, person_id)
);

CREATE INDEX IF NOT EXISTS idx_team_members_person ON team_members (person_id);

-- 团队管理员关联：账号 ↔ 团队，多对多，只有 account_level='team_admin' 的账号才会出现在这里。
-- 一个管理员可管多个团队；一个团队可有多个管理员（人员变动不必迁移团队数据）。
-- 复合主键保证同一账号对同一团队只有一条关系；user 索引支撑「反查我管哪些团队」。
CREATE TABLE IF NOT EXISTS team_admins (
  team_id UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  PRIMARY KEY (team_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_team_admins_user ON team_admins (user_id);

-- 团队项目的角色：进入该项目时的"项目角色"，优先级高于人员自身的角色。
-- 允许为空：为空表示"沿用人员角色"，这是默认状态。
--
-- 与 people 同样改为引用 roles.id：理由见 people 段的说明（key 要能公司内唯一）。
ALTER TABLE team.projects ADD COLUMN IF NOT EXISTS role_id UUID REFERENCES roles(id) ON DELETE SET NULL;
UPDATE team.projects p SET role_id = r.id
FROM roles r
WHERE p.role_id IS NULL AND p.role_key IS NOT NULL AND p.role_key <> '' AND r.key = p.role_key;
ALTER TABLE team.projects DROP CONSTRAINT IF EXISTS projects_role_fk;
ALTER TABLE team.projects DROP COLUMN IF EXISTS role_key;

-- 单人分区的 role_key 列原本只是为了与团队表同构（单人模式没有角色，恒为空）。
-- 去掉它，改成与团队表同构的 role_id（恒为 NULL）：两套表仍共用同一份查询 SQL，
-- 因此列必须存在；但它不会有人写，也不会命中任何角色。
-- 之所以不顺带把 role_key 留着当"同构列"：列名叫 key 却永远为空，比没有更容易误用。
ALTER TABLE solo.projects ADD COLUMN IF NOT EXISTS role_id UUID REFERENCES roles(id) ON DELETE SET NULL;
ALTER TABLE solo.projects DROP COLUMN IF EXISTS role_key;

-- 到这里 people_role_fk 与 projects_role_fk 都已删除，roles.key 不再被任何外键引用，
-- 可以安全地去掉它的全局唯一约束了。老库里它是 UNIQUE 约束（contype='u'），
-- DROP INDEX 对约束无效，两种形态都清。
ALTER TABLE roles DROP CONSTRAINT IF EXISTS roles_key_key;
DROP INDEX IF EXISTS roles_key_key;

-- R2 对象名：空串表示该包尚未镜像到 R2（历史包在上传后才会有）。
-- 下载时 cos_key 非空则 302 跳转到 R2 签名直链，绕开本机带宽；
-- 为空则走本地流式，同时后台补传。磁盘始终是权威副本，此列只是加速开关。
DO $$
DECLARE
  s TEXT;
BEGIN
  FOREACH s IN ARRAY ARRAY['team', 'solo'] LOOP
    EXECUTE format($q$ALTER TABLE %I.builds ADD COLUMN IF NOT EXISTS r2_key TEXT NOT NULL DEFAULT ''$q$, s);
  END LOOP;
END $$;

-- upload_sessions · 浏览器直传 R2 的上传会话。
--
-- 存在的理由：Cloudflare Tunnel 免费版请求体上限 100 MB，300 MB 的包传不到本机。
-- 改成浏览器拿预签名 URL 直接 PUT 到 R2，字节完全不经过本机和 Tunnel。
-- 这里记录"谁在什么时间要把多大的什么文件放到哪个 key"，用于：
--   1) 签发预签名 URL 后校验回执（大小、content-type）；
--   2) 记住 R2 上有哪些孤立对象，会话过期后清理；
--   3) 回拉本地时定位源对象。
-- 状态机：pending（已签发 URL，等浏览器上传）→ uploaded（R2 已确认）→ completed（已回拉并入库）；
--         任一步失败或超时则 expired。
CREATE TABLE IF NOT EXISTS public.upload_sessions (
    token            TEXT PRIMARY KEY,
    -- key 是 R2 对象名，形如 direct/{token}.apk；与 final 的 uploads/ 路径分开，便于区分来源。
    r2_key           TEXT NOT NULL,
    -- 声明的大小与类型来自前端选文件时的信息，用于校验实际对象，防止偷换大小。
    declared_size    BIGINT NOT NULL,
    content_type     TEXT NOT NULL,
    file_ext         TEXT NOT NULL,
    original_name    TEXT NOT NULL DEFAULT '',
    state            TEXT NOT NULL DEFAULT 'pending',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at       TIMESTAMPTZ NOT NULL,
    -- 会话所属公司：R2 按公司隔离后，commit / abort 时需要凭它选中该公司的桶。
    -- 不从 r2_key 解析（key 里虽有租户前缀，但那是偶然的命名习惯，
    -- 一旦 key 结构变化就会静默取到空值），而是显式记录归属。
    tenant_id        UUID REFERENCES tenants(id)
);

-- 存量会话没有归属：留 NULL，取值时按空串处理（视为未绑定公司）。
ALTER TABLE public.upload_sessions ADD COLUMN IF NOT EXISTS tenant_id UUID REFERENCES tenants(id);

-- 过期清理按 expires_at 扫描；只关心未完成的会话。
CREATE INDEX IF NOT EXISTS idx_upload_sessions_pending
    ON public.upload_sessions (expires_at)
    WHERE state IN ('pending', 'uploaded');

-- ---------------------------------------------------------------------------
-- R2 对象存储配置（每公司一份，与 system_settings 同行）
--
-- 为什么加在 system_settings 而不是新表：一家公司一份配置，与 Webhook 是
-- 同一个粒度。另起一张表会引入 1:1 关联，每次读取都要多一次 JOIN 或两次查询，
-- 而这个配置在下载热路径上会被频繁读取。
--
-- r2_secret_key 存的是 AES-GCM 密文（带 v1: 前缀），不是明文也不是摘要：
-- 签名请求必须还原原文，摘要无能为力。加密与派生在 internal/secret，
-- AUTH_SECRET 变更会导致旧密文解不开，那时需要管理员重新填写。
--
-- 五列全空 = 未启用 R2，下载走本机磁盘，与改造前一致。
-- 不加 NOT NULL 约束的理由同 webhook_*：默认值已表达"未配置"，
-- 再加约束会让存量行迁移时被迫填一个假值。
ALTER TABLE system_settings ADD COLUMN IF NOT EXISTS r2_account_id      TEXT NOT NULL DEFAULT '';
ALTER TABLE system_settings ADD COLUMN IF NOT EXISTS r2_access_key_id   TEXT NOT NULL DEFAULT '';
ALTER TABLE system_settings ADD COLUMN IF NOT EXISTS r2_secret_key      TEXT NOT NULL DEFAULT '';
ALTER TABLE system_settings ADD COLUMN IF NOT EXISTS r2_bucket          TEXT NOT NULL DEFAULT '';
ALTER TABLE system_settings ADD COLUMN IF NOT EXISTS r2_public_base_url TEXT NOT NULL DEFAULT '';
