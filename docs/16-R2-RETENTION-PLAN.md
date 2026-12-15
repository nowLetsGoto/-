# R2 存储治理 · 决策记录与实现方案

> 2026-11-26 · 依据用户 Q1—Q10 的答复整理
> 状态：决策已定，但 Q3 存在必须解决的设计冲突，见 §2
>
> **⚠️ 本文前半为 2026-11-26 的历史决策记录（保留原样，便于追溯）。**
> **与下文冲突的现行实现口径见文末「2026-12-15 修订：留存规则与人工删除」——淘汰规则、人工删除语义、自动补传行为均已更新，以该节为准。**

## 1. 已确认的决策

| 编号 | 决策 | 说明 |
| --- | --- | --- |
| **Q1** | 66 是**平台级**，所有项目所有包合计 | 不再是按组 66，而是全平台窗口 66 |
| **Q2** | **每租户 9GB**，Cloudflare 凭据按租户独立登录使用 | 多租户各自独立桶/凭据 |
| **Q3** | 淘汰**只删 R2 对象，不删数据库记录**，只写日志 | 数据库保留完整历史 |
| **Q4** | 巡检 **每 2 小时** | 检查 R2 是否超出预算 |
| **Q5** | 孤儿对象**需人工删除**；人工在平台删除包 → 同时删 R2 与数据库 | 自动不删孤儿 |
| **Q6** | 显示容量预估 | 放在「应用」菜单头部 |
| **Q7** | **不单独建存储管理页** | 并入「应用」菜单头部 |
| **Q9** | 保留 `last_accessed_at` | 越久未下载 → 越先被淘汰 R2 对象 |
| Q8 | `pin_kind` 只保留 `manual` | 按推荐，砍掉 `release` |
| Q10 | 现有孤儿对象暂不自动删 | 等人工在平台确认 |

## 2. ⚠️ 必须解决的冲突：Q3 会让直传包彻底失效

### 实测证据

```
✅ 有本地: 57fabb39...apk（早期普通上传）
✅ 有本地: 8d4c8fa7...apk（早期普通上传）
❌ 无本地: 42337309...apk  → r2=direct/0bb62f67...
❌ 无本地: 71f3052e...apk  → r2=direct/043a7573...
❌ 无本地: 499d45de...apk  → r2=direct/1d828823...
❌ 无本地: af919c8d...apk  → r2=direct/ec449a0f...
```

**原因**：早前为修复"发布接口慢"，直传包（浏览器直接 PUT 到 R2）不再落盘到本机，
`Create` 只写数据库 + 记录 `r2_key`，本地无文件。

**后果**：Q3 规定"淘汰只删 R2 不删数据库"——对这 4 个包，删掉 R2 对象后：

- CDN 直链 → 404
- 本地回退（`streamFile` 的 `os.Open`）→ 文件不存在，返回 NotFound
- 数据库记录还在 → 用户看到包、点下载、永远失败

**这不是理论风险，是当前数据里已经存在的 4 个包。**

### 三个可选解法

| 方案 | 做法 | 代价 |
| --- | --- | --- |
| **A（推荐）** | 淘汰时若本地无文件，**不删 R2**，只记日志标记"无法淘汰：无本地副本" | 该包占着 R2 空间，但至少能下载 |
| **B** | 淘汰前先把 R2 对象下载回本地，再删 R2 | 淘汰变成一次 119MB 下载，慢且耗本机带宽 |
| **C** | 改回"直传也落盘本地"，恢复双副本 | 发布接口重回 50 秒慢，且本机磁盘翻倍 |

**推荐 A**：淘汰的目的是省 R2 空间，但如果删了会导致包不可用，那不如不删——
留一个"候选但跳过"的标记，等你人工决定（可配合 Q5 的人工删除）。

## 3. Q2 的额外影响：凭据按租户独立

"Cloudflare 配置数据根据每个租户进行登录使用"意味着：

- 每个租户有自己的 R2 桶 + Access Key
- 9GB 预算是**每租户独立判断**
- 需要新增租户级配置表（现在 R2 配置是全局环境变量）

需要新增：

```
tenant_storage_config 表：tenant_id / account_id / bucket / access_key / secret_key / quota_bytes
```

以及 `R2` 客户端从"单例"改成"按租户获取"。

**❓需确认**：现在只有一个租户（默认公司），是否**先按全局 9GB 实现**，
租户级凭据留到真正多租户时再做？否则本轮改动会翻倍。

## 4. 实现方案（按 Q1/Q3/Q9 定稿）

### 4.1 字段语义调整

| 字段 | 调整 |
| --- | --- |
| `r2_state` | 新增值 `evicted`（R2 已淘汰但数据库保留） |
| `r2_bytes` | 淘汰后置 0，表示"不在 R2" |
| `pin_kind` | 仅 `manual` |
| `last_accessed_at` | 保留（Q9），淘汰排序主依据 |

### 4.2 淘汰算法（Q1 平台级 66）

```
输入：全平台所有包（跨项目、跨环境、跨平台）
1. 排除 pin_kind != '' → 固定永不淘汰
2. 排除本地无副本的（§2 方案 A）
3. 按 last_accessed_at ASC, created_at ASC 排序
4. 若总量 > 66 或 已用 > 9GB：
     从最旧开始，逐个标记为淘汰候选，直到满足 66 且 ≤ 9GB
输出：待淘汰 id 列表
```

**注意 Q1 的语义变化**：全平台 66 个，意味着"项目 A 传 40 个 + 项目 B 传 30 个 = 70 个"，
会有 4 个被淘汰。

### 4.3 执行淘汰（Q3：只删 R2）

```
对每个候选：
1. 若本地无副本 → 跳过并记日志（§2 方案 A）
2. 删 R2 对象
3. UPDATE r2_state='evicted', r2_bytes=0
4. 写审计日志（不删数据库行）
```

### 4.4 人工删除（Q5）

平台界面删包时：删 R2 对象 → 删本地文件 → 删数据库行（含级联 share）。
现有 `Delete` 已实现（任务 1），无需额外改动。

### 4.5 容量展示（Q6/Q7）

放在「应用」菜单（`/apps`）页头部：
- 进度条：已用 X GB / 9 GB
- 预估：还能传 N 个包（按平均包大小）
- 超限时红字提示

## 5. 待你确认的 3 件事

### ❓ 确认 1：Q3 的冲突怎么解（§2）
- **A（推荐）**：本地无副本的包跳过淘汰，只记日志
- B：淘汰前下载回本地
- C：改回直传也落盘

### ❓ 确认 2：Q1 全平台 66 是否太紧
当前已有 13 个包。全平台 66 个只剩 53 个名额给所有项目。
按 106MB/包算，66 个约 7GB，接近 9GB 预算——两个限制几乎同时触发。
**是否改为"每租户 66 个"更合理？**

### ❓ 确认 3：Q2 租户级凭据是否本轮就做
现在只有 1 个租户。租户级凭据需新增配置表 + 改造 R2 客户端为按租户获取，
工作量约翻倍。
- **先做全局 9GB**（本轮），租户级留待多租户时
- 或本轮就做租户级

## 6. 后续执行顺序

| 阶段 | 内容 | 依赖 |
| --- | --- | --- |
| 3 | 淘汰算法（平台级 66 + 9GB） | 确认 1、2 |
| 4 | 执行淘汰（只删 R2） | 阶段 3 |
| 5 | Worker（2 小时巡检） | 阶段 4 |
| 6 | 容量统计接口 | 无 |
| 7 | 「应用」页头部容量条 | 阶段 6 |
---

# 追加需求：每晚 12 点从 R2 反向同步到数据库

> 2026-11-26 18:00 用户提出
> 场景：① 数据库误删/回滚后的恢复；② 补录未入库的对象

## 7. 技术前提核实结果

实测孤儿对象 `direct/689a0049-...apk` 的 R2 元数据：

```
ContentType:        application/vnd.android.package-archive
ContentLength:      124927223
LastModified:       2026-11-26 06:59:55 UTC
ContentDisposition: (空)
自定义 Metadata:    (空 —— 没有任何业务元数据)
```

**R2 对象当前不含任何业务字段**，直接同步只能恢复出残缺记录：

| 数据库字段 | 能否恢复 |
| --- | --- |
| `file_size` / `platform` / `file_ext` / `r2_key` | ✅ 能 |
| `created_at` | ⚠️ 近似（LastModified 是上传完成时间） |
| `app_name` / `package_id` / `version` / `build_number` | ❌ 不能 |
| `changelog` / `original_file_name` / `owner_user_id` | ❌ 不能 |
| **`project_id`**（NOT NULL + 外键） | ❌ **不能，阻塞** |
| `environment` | ❌ 不能 |

## 8. 关键架构约束：key 无法携带项目

上传链路决定了项目信息出现得太晚：

```
① IssueUploadTicket  只知道 fileName / size / contentType —— 无项目
② 浏览器 PUT 到 R2   key 在此刻已固定
③ StageFromR2        只知道 uploadToken —— 无项目
④ Create(commit)     项目在这里才由 resolveProject 确定
```

`UploadTicketInput` 只有 3 个字段（fileName / size / contentType），前端也没有项目上下文。
**因此"改 key 携带项目"需要改前端与契约，不是纯后端改动。**

## 9. 推荐方案：commit 后补写元数据

既然 `SetContentDisposition` 已证明可以用 `CopyObject` 改写对象元数据，
就在 `Create` 成功后（项目、环境、应用名全部已知）补写完整业务元数据。

### 9.1 写入的元数据

```go
// CopyObject with MetadataDirectiveReplace，写入以下 x-amz-meta-*：
meta-project-key    = 项目 key（如 world2-1）
meta-environment    = test / prd / hotfix / pre
meta-app-name       = 景田
meta-package-id     = uni.UNIeebddc7
meta-version        = 26.9.1
meta-build-number   = 873
meta-owner          = 上传者 userID
meta-build-id       = 包 id（同时也用于校验 key 与记录对应）
meta-original-name  = 原始文件名
```

体积约 300 字节/对象，可忽略。

### 9.2 与现有补写合并

`prewarmCDNAsync` 里已经在调 `SetContentDisposition`（一次 CopyObject）。
把业务元数据合并进同一次 CopyObject，**不增加额外请求**。

### 9.3 每晚同步流程

```
01. 列出 R2 所有对象
02. 查数据库所有 r2_key
03. 差集 = 孤儿对象
04. 对每个孤儿：
     a. 读 x-amz-meta-project-key 等元数据
     b. 若元数据完整 → 按原 project/environment/appName 等重建数据库记录
     c. 若元数据缺失（历史对象）→ 记入"待人工确认"清单，不自动入库
05. 写同步报告到日志
```

### 9.4 幂等性

- 用 `r2_key` 做唯一判据：已存在的跳过
- 重建的记录 `id` 用 key 里的 uuid（`direct/{uuid}.apk` → uuid）
- 若该 uuid 已存在于数据库 → 跳过（说明没丢）

### 9.5 历史对象的处理

现有 9 个对象都没有业务元数据。同步脚本会跳过它们并列出清单，
需人工指定项目后再入库（对应 Q5 的人工处理原则）。

若你希望它们也能自动恢复，可以现在补跑一次元数据写入——
但需要人工确认每个对象属于哪个项目。

## 10. 三件事的依赖关系

```
补写元数据（§9.1）
    ↓ 前提
每晚同步（§9.3）
    ↓ 协同
Q3 淘汰只删 R2 不删数据库
```

注意 **Q3 与同步的关系**：Q3 淘汰后数据库记录仍在，所以同步不会把它当孤儿。
同步真正处理的是"数据库记录不存在但 R2 对象存在"——即误删或回滚。

---

# 决策定稿（2026-11-26 18:10）

## 已采纳

| 项 | 决定 | 落地状态 |
| --- | --- | --- |
| **上传带项目 key** | 前端上传按钮把当前项目 key 传给后端，编进 R2 对象路径 | ✅ 本轮已实现 |
| **Q3 冲突** | 不处理（接受"本地无副本的包被淘汰后无法下载"的风险） | ✅ 按用户决定 |
| **配额粒度** | 每租户（= 每平台管理员 = 每公司）独立 9GB | 待实现 |
| **66 窗口粒度** | 每租户 66 个，不是全平台 | 待实现 |
| **Q2 租户级凭据** | 只做"每租户 9GB 配额校验"，不做租户级 R2 凭据 | 待实现 |

## R2 对象 key 新结构

```
{tenantID}/{projectKey}/direct/{token}.{ext}

例：a1b2c3d4-.../world2-1/direct/ec449a0f-....apk
```

**收益**：
- 对象自带租户 + 项目归属，每晚反向同步可仅凭 key 还原
- 多租户天然隔离（不同租户的对象在不同前缀下）
- 仍用 UUID 作文件名，不可枚举，安全性不变

**兼容性**：数据库存的是完整 `r2_key`，下载直接用它，新旧格式并存不影响功能。
历史对象（`direct/xxx.apk`、`test/android/xxx.apk`）无归属信息，反向同步时需人工确认。

## 实现细节

- `UploadTicketInput` 新增 `project` 字段（前端上传时取 `useCurrentProject().key`）
- `IssueUploadTicket` 提前调 `resolveProject` 校验项目存在与访问权限——
  避免用户传完 300MB 才在 commit 阶段发现项目无效
- 租户 ID 从 `authctx.ScopeFrom(ctx).TenantID` 读取
- 删除已废弃的 `DirectKeyOf`（无调用点，且路径拼法已过时）

## 9GB 配额校验规则（待实现）

```sql
-- 每租户已用 = 该租户下所有包的 r2_bytes 之和
SELECT COALESCE(SUM(b.r2_bytes), 0)
FROM builds b
JOIN projects p ON p.id = b.project_id
WHERE p.tenant_id = $1 AND b.r2_state = 'synced'
```

上传前预检：`已用 + 新包大小 > 9GB` 则拒绝，提示"存储空间不足，请先清理"。

淘汰：按 `last_accessed_at ASC, created_at ASC` 排序，从最旧开始删 R2 对象直到满足 9GB 与 66 个。

**注意**：淘汰只删 R2、不删数据库（Q3）。若该包本地无副本，淘汰后不可下载——用户已确认接受此风险。

---

# 收尾：剩余项的决定（2026-11-26 20:10）

任务 1—7 已完成并上线。以下是**明确决定不做**与**已知缺口**，记录原因以免重复讨论。

## 一、已决定不做

### pin（固定包，永不淘汰）—— 暂不做

现状：`pin_kind` 字段存在，淘汰算法会读它，但**没有任何写入途径**，
也没有界面入口（Q7 已定不建存储管理页）。相当于"防盗门装了没配钥匙"。

决定：暂不做。字段保留，将来需要时最小改法是**复用已有的
`PUT /builds/{id}`** 加一个 `pinned` 字段，前端在包列表的更多菜单里
加一项即可——不必新增路由，也不必建新页面。

何时该做：一旦出现"重要版本被淘汰误伤"的情况，优先级立即提升。

### 每晚 12 点从 R2 反向同步到数据库 —— 暂不做

它要解决的问题：R2 上有对象、数据库里没记录（孤儿对象），
界面上永远看不见却一直占空间。作用是**把这类对象补回数据库**。

为什么暂不做，有三个理由：

1. **Q3 已消除主要来源**：淘汰只删 R2、不删数据库，所以淘汰不会产生孤儿。
   人工删包两边同删，也不会。剩下的只有"数据库事故 / 上传中断"两类，
   属异常而非日常。
2. **当前前置能力缺失**：R2 对象上只有 ContentType / ContentLength /
   LastModified，**没有任何业务字段**。反向同步无法判断一个孤儿属于
   哪个项目、什么版本，只能补出残缺记录。
3. **规模不匹配**：1 个租户、13 个包，为这点数据维护一套同步链路不划算。

若将来要做，顺序是：

```
① 上传时把业务信息写进对象元数据
   （r2.go 的 SetContentDisposition 已证明可行：CopyObject +
    MetadataDirectiveReplace，把 x-amz-meta-* 一并塞进同一次复制，
    不增加额外请求）
② 每晚扫描 R2 与数据库的差集
③ 元数据完整的自动重建；缺失的列入"待人工确认"，不猜归属
```

## 二、已知缺口（本次未修）

### 上传前没有配额预检

现状：`IssueUploadTicket` 只校验单文件大小上限（`MaxUploadMB`），
**不检查租户剩余额度**。也就是说可以一直传，直到 2 小时巡检才发现超额。

后果：超额期间新包照常入库，随后按"最久未访问优先"被淘汰——
可能出现"刚传上去就被淘汰"的异常体验。

修法（未做）：在 `IssueUploadTicket` 里查一次
`StorageUsageOf(tenantID).TotalBytes + 新包大小 > retentionMaxBytes`
则拒绝，提示"存储空间不足，请先清理"。

> 注意：`retentionMaxBytes` 在 service 包里是未导出常量，
> 而 `StorageUsage` 接口已把 `QuotaBytes` 下发。预检直接复用
> 已有的 `s.StorageUsage(...)` 即可，不必新增查询。

### 历史包没有 last_accessed_at

本次修复（commit 72645f0）让下载开始写 `last_accessed_at`，
但历史包在该修复前下载过，其字段仍为 NULL。
它们会在**下一次被下载时补上**，无需回填——
排序逻辑把 NULL 视为"从未访问"，恰好与事实相符。

## 三、任务完成情况

| 任务 | 状态 | 交付 |
| --- | --- | --- |
| 1 修 Delete 不删 R2 泄漏 | ✅ | `removeBuildBytes` 统一清理两份字节 |
| 2 七个治理字段 | ✅ | schema 双分区加列 + 存量回填 |
| 3 淘汰算法 | ✅ | `PlanRetention` 纯函数，7 个单测 |
| 4 执行淘汰 | ✅ | 只删 R2、记录保留，集成测试锁定 |
| 5 巡检 Worker | ✅ | 每 2 小时，遍历租户 × 两分区 |
| 6 用量统计接口 | ✅ | `GET /storage/usage`，合并两分区 |
| 7 应用页容量条 | ✅ | 三档视觉，取不到就不显示 |
| 补 `last_accessed_at` | ✅ | 与下载计数合并为一条 SQL |
| pin 接口 | ⏸ 决定不做 | 见上 |
| 反向同步 | ⏸ 决定不做 | 见上 |
| 上传配额预检 | ⚠ 已知缺口 | 见上 |

---

# 2026-12-15 修订：留存规则与人工删除（现行实现口径）

> 对应实现：`server/internal/service/build_retention.go`、`build_evict.go`、`build_mutation.go`、`build_r2.go`、`repository/build_retention.go`、`handler/build_mutation.go`、`web/src/pages/distribution/PackagesPage.tsx`
> 本节与上文冲突之处，**一律以本节为准**。

## 1. 淘汰规则：两条规则并行，结果取并集

巡检节奏与候选集不变：服务启动立即跑一轮 + 每 **2 小时**一轮（`retention_worker.go`），遍历租户 × team/solo 分区；候选集仍是 `r2_state = 'synced' AND r2_bytes > 0` 的包（`pending` / `evicted` 不参与）。

### 1.1 配额规则（原 `PlanRetention`，逻辑未改）

- 每租户 **66 个版本** + **9 GiB** 两条约束同时生效；
- 固定包（`pin_kind` 非空）直接保留、不参与竞争，但占用额度；
- 其余按「最近被下载（`last_accessed_at`）→ 最近上传（`created_at`）」排序，从队首保留，直到任一约束被打破，**从这一条起剩余全部淘汰**（一次截断，不是逐个比较）；
- **配额统计全部环境**：test / hotfix / pre / prd 一并计入。

### 1.2 非 test 超期规则（新增 `PlanPlatformAgeEviction`）

- 只处理 `environment != test` 的包；**test 包不参与此规则**（仍受配额规则约束）；
- 按端（android / ios / harmony）分组，每组取该端**所有非 test 包（含固定包）中最大的 `created_at`** 作为 anchor；
- `cutoff = anchor.AddDate(0, -4, 0)`（常量 `retentionAgeMonths = 4`）；
- 非 test 且 `created_at.Before(cutoff)` 的包进入淘汰；**固定包豁免**（但可参与定 anchor）；
- 每端至少保住最新的那个包，窗口随该端下一次发布向后滚动；某端没有任何非 test 包则无动作；
- 边界是严格的 `Before`：恰好等于 cutoff 的包保留；
- anchor 范围是「租户 × 端」，同一公司多个应用在同一端共用一条时间线。

### 1.3 合并与执行

- `PlanTenantEviction(candidates)` = `PlanRetention(candidates).Evict` ∪ `PlanPlatformAgeEviction(candidates)`，按 ID 去重（同一个包命中两条规则只处理一次）；
- 执行路径不变：`ensureLocalCopy` 安全闸（本机须存在且大小吻合，否则 `PullLocal`，仍失败则跳过）→ `DeleteObject` → 批量 `MarkEvicted`（`r2_state='evicted'`、`r2_bytes=0`、`r2_synced_at=NULL`，**`r2_key` 保留**）；
- 只删 R2 对象：数据库行、本机文件、下载次数、分享授权保留；下载自动回落本机流式，卡片保留并显示「同步到 R2」。
- 淘汰与人工清理共用 `deleteR2ObjectWithLocalCopy`（安全闸 + 删对象），避免两处语义漂移。

### 1.4 自动补传只服务 pending / failed

- `syncToR2Async` 入口拦截 `r2_state == 'evicted'`：下载（`ResolveFile` / `ResolveSharedFile`）不再把已淘汰 / 已人工清空的包自动推回 R2；
- `evicted` 只能由管理员点「同步到 R2」（`POST /api/v1/builds/{id}/sync-to-r2`，`build_resync.go` 独立实现）重推；
- `pending` / `failed`（从未成功上传过）的包仍会在下载时自动补传一次。

## 2. 人工删除：两档强度

`DELETE /api/v1/builds/{id}`（需 `build.delete`），由 query 参数 `deleteLocal` 区分：

| `deleteLocal` | 行为 | 审计动作 |
| --- | --- | --- |
| 缺省 / `false` | **只清 R2 对象**：校验 `synced` 且 `r2_key` 非空、租户已配置 R2 → 过安全闸 → `DeleteObject` 成功 → `MarkEvicted`。不删数据库行、不删本机文件、不动分享授权；卡片保留并显示「同步到 R2」 | `build.r2_cleared` |
| `true` | 原彻底删除：删数据库行（分享授权级联）→ 删本机文件 → 删 R2 对象；下载页与分享链接失效 | `build.deleted` |

- 默认模式的 400 拒绝条件：包当前不在对象存储中（`pending` / `evicted`）、租户未配置对象存储、本机缺可用副本且拉回失败（此时保留 R2 对象，避免出现「R2 删了、本机也没有」的不可恢复状态）；
- 非法 `deleteLocal`（非布尔值）→ 400「deleteLocal 必须是布尔值」；
- 老客户端不传参数即走「只清 R2」这一更安全的默认；
- 前端删除确认弹窗新增复选框「同时删除本机安装包与版本记录」，**默认不勾选、每次打开弹窗重置**；标题 / 主按钮 / 说明 / 警告 / 成功提示随勾选态切换；请求期间禁用勾选与关闭；
- `r2State === 'evicted'` 时显示「同步到 R2」按钮的既有条件不变。

## 3. 边界与未改项

- 未新增状态值、无数据库迁移，完全复用 `evicted`；
- 上传前仍无配额预检（见上文「已知缺口」），超额后仍靠巡检收敛；
- `AddDate(0, -4, 0)` 遇月末按 Go 日期规范化（如 6-30 → 3-2），与自然月差 1–2 天；
- 本机缺少副本且拉不回时：自动淘汰跳过本轮、人工清理返回 400 拒绝；
- solo 分区无公司归属（`TenantID` 恒为空），R2 本就不生效，默认清理会返回 400「未配置对象存储」；
- 现有 `docs/18-LOCAL-MIRROR-PLAN.md` 的淘汰执行/重推章节仍与实现一致；其「人工删除」相关表述以本节为准。
