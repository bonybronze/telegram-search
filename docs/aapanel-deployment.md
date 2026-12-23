# 宝塔 Go 项目部署

服务器在 `/home/website/idcsobot` 检出 `main`，用 Go 1.26+、Node.js 22.12+、pnpm 10 和 Linux 的 `flock` 构建。宝塔负责运行 Linux 二进制，应用连接 MySQL 8.0+。在部署账户的终端确认 `go`、`node`、`pnpm` 在 `PATH` 中。Go SDK 位于其他目录时，可以用 `STARINDEX_GO=/绝对路径/go sh scripts/deploy-aapanel.sh` 指定。

## 首次部署

服务器可通过 HTTPS 克隆公开仓库。若项目目录已是该仓库的检出，直接进入「日常更新」。

```sh
git clone --branch main https://github.com/itboy666/telegram-search.git /home/website/idcsobot
cd /home/website/idcsobot
sh scripts/deploy-aapanel.sh
```

在宝塔「网站 → Go项目 → 添加项目」填写项目配置。[宝塔官方说明](https://docs.bt.cn/user-guide/site/go/) · [aaPanel 官方说明](https://www.aapanel.com/docs/Function/go.html)

| 面板字段 | 值 |
| --- | --- |
| 项目执行文件 | `/home/website/idcsobot/runtime/bin/starindex` |
| 项目名称 | `idcsobot` |
| 项目端口 | `8088` |
| 执行命令 | `/bin/sh /home/website/idcsobot/scripts/start-aapanel.sh idcsobot 127.0.0.1:8088` |
| 运行用户 | `root` 用于启动脚本，该脚本将 Go 进程切换至站点专用账户 `idcsobot` |
| 开机启动 | 开启 |
| 放行端口 | 关闭 |
| 绑定域名 | `idcso.iid.hk`，开启外网映射和 HTTPS |

Nginx 将域名请求转发到 `http://127.0.0.1:8088`，保留原始 `Host`，并用 `proxy_set_header X-Forwarded-Proto $scheme;` 把访问协议传给 Go。HTTPS 转发头用于安装向导和会话安全判断。反向代理设置可参考 [Nginx 配置示例](../deploy/nginx.conf)。

首次安装访问 `https://idcso.iid.hk/install`。安装码在服务器项目目录的 `.install-token` 中。[服务器初始化安装](installation.md#四步安装)

已有站点沿用服务器的 `.env`、两份密钥、安装锁、数据库和 `runtime` 目录。切换到宝塔前，停止该站点原有的服务进程，避免重复运行同一机器人的长轮询。

## 日常更新

在开发机提交修改并推送到 `main`，然后用下面的命令更新服务器。

```sh
cd /home/website/idcsobot
git pull --ff-only && sh scripts/deploy-aapanel.sh
```

脚本按锁文件安装依赖，完成前端和 Go 构建后再发布产物。命令成功后，在宝塔项目的「服务状态」点击「重启」，然后检查本机和公开站点。

```sh
curl -fsS http://127.0.0.1:8088/healthz
curl -fsS https://idcso.iid.hk/healthz
```

涉及数据库结构的版本，先备份数据库和服务器密钥。部署并重启后，用超级管理员登录「系统设置 → 数据库升级」，查看待升级项并执行升级。也可以使用有权读取服务配置的账户在终端运行以下命令。

```sh
/home/website/idcsobot/runtime/bin/starindex migrate --root /home/website/idcsobot
```

包含 `017_submission_members` 的版本应在构建成功后、重启服务前执行上述迁移命令，避免新进程在收录人数列尚未创建时处理投稿。迁移仅添加可空字段，旧版进程可继续使用升级后的数据库。

包含 `018_channel_ingestion` 的版本同样应在重启前完成迁移，再显式启用需要自动收录的频道，详见[频道自动收录](channel-ingestion.md)。未配置的频道不会自动入库。

包含 `019_resource_metadata_tags` 的版本新增历史资源标签补全检查点。先执行迁移再重启，Web 服务会按每批 200 条自动追加 Telegram 标题、简介中的 `#标签`，并重建搜索词项；无需重新采集、手动修改资源或重发频道帖子。重复迁移保留进度，历史审核状态与完整内容不变。自动提取采用追加合并方式，旧标签不会因简介变化被自动删除；需要删除时在资源标签中人工调整。检查进度可比较 `ts_resource_search_state` 中 `id=2` 的 `last_resource_id` 与 `ts_resources` 的最大 ID。

服务器配置和密钥集中保存在项目目录的 `.env`、`.bot-token.key`、`.commerce.key`，随数据库一并独立备份。

包含 `023_group_control_panel` 的版本须在构建后、重启前执行迁移。迁移为 `ts_bot_groups` 增加 4 个默认关闭的管理字段（行数、链接按钮、重复消息、进退群提示清理），并一次性使旧权限缓存失效；不会自动给已有群启用删除规则。重启后用群内 `/groupsettings` 打开新面板，点击“重新检查权限”确认实时权限。

包含 `024_group_search_toggle`、`025_group_spam_guard` 的版本也须在构建成功后、重启前使用新二进制执行上述 `migrate` 命令。群搜索开关默认开启；迁移增加垃圾拦截、关键词和最近删除诊断字段，重复执行保留已有配置。新进程会直接读取搜索开关并写入删除诊断，不能等重启后再补列，也不能依赖仍在运行的旧进程识别新版本迁移。垃圾拦截的默认开启策略见下方 `027_group_spam_defaults`。

包含 `026_bot_update_queue` 的版本同样要在重启前执行迁移。该迁移新增持久化 Telegram 更新队列；Webhook 只有在更新成功写入 MySQL 后才返回成功，随后由机器人进程的队列 worker 执行业务。线上项目应继续以 `all` 模式运行，使 HTTPS 接收接口、机器人 worker 和更新队列在同一个项目进程中启动。

重启后登录「系统设置 → 机器人连接」，在 Webhook 区域设置当前站点 HTTPS 地址（例如 `https://idcso.iid.hk/api/telegram/webhook`）和并发连接数。确认 aaPanel 的 HTTPS 站点将该路径原样反向代理到 Go 项目 `127.0.0.1:8088`，不能拦截、改写路径或要求额外的浏览器验证。机器人必须在 Webhook 所用域名可以从 Telegram 公网访问后再启用。后台会展示 Telegram 待投递数、本地队列积压数及失败数；若线上已有未登记的远端 Webhook，系统会暂停长轮询并提示检查，不会擅自删除。点击「删除并切回长轮询」会保留 Telegram 待处理更新，切换完成后无需重启。

包含 `027_group_spam_defaults` 的版本需使用新二进制执行 `migrate`。此迁移将垃圾拦截总开关、联系人名片、任务清单及外部引用三个严格选项默认设为开启，并一次性为已有群开启四项；之后重复升级保留管理员手动修改的配置。普通成员新发的联系人名片会直接静默删除，关闭群搜索也不影响拦截；不清理历史消息。确认机器人拥有删除消息权限，升级后可在「机器人管理 → 群组安全」按群调整规则。

包含 `028_group_spam_ban` 的版本需在构建成功后、重启前使用新二进制执行 `migrate`。新增 `spam_ban_users` 默认关闭，已有群不会自动启用封禁，重复迁移保留配置。上线后可在「机器人管理 → 群组安全」或群内广告拦截面板按群启用；机器人必须具备删除消息和限制成员权限。超级群封禁会连带清除该成员历史消息，解封不能恢复；普通群不保证永久禁入。详见[删除并封禁的处理边界](go-group-management.md#删除垃圾信息并封禁发送者)。

包含 `029_group_automation` 的版本需在构建成功后、重启前使用新二进制执行 `migrate`。升级增加定时消息、发送节流、关键词规则和回复回执表，群定时消息与关键词回复默认关闭，免费任务额度默认 5 条。重复升级保留已配置的额度、任务和规则。以 `all` 或 `bot` 模式运行时自动启动定时消息 worker。后台入口为「群组安全 → 自动化」和「系统设置 → 群管自动化」，按角色授予对应操作及字段权限后可使用。

包含 `036_group_message_length_default` 的版本需在重启前执行新二进制的 `migrate`。新群的 `message_max_chars` 默认 200；迁移会把现有值为 0 的群一次性回填为 200，包括此前手动设为不限字数的群，非零自定义值保留。超长消息不依赖关键词，直接删除且不进入搜索；管理员/群主豁免。之后管理员可在群组安全中将本群改为其他上限或设为 0 关闭。

包含 `030_catalog_scale` 的版本同样需要先构建、执行 `migrate`，再重启服务。此迁移增加搜索筛选索引、帖子范围生成列、目录版本和共享缓存表，不修改资源正文。生成列和索引的首次建立可能重建资源表，应在低峰期预留时间和磁盘空间；重复执行保留资源、版本与缓存。缓存不依赖 Redis，资源与搜索索引提交时会同步递增目录版本。旧 PHP 采集程序和手写 SQL 不经过 Go 的失效流程，不应继续混用。百万条验收、查询边界与缓存监控见[搜索性能与验收](search-performance.md)。

包含 `031_bot_submission_batches` 的版本在构建后、重启前执行新二进制的 `migrate`。此迁移仅增加私聊批量收录的逐项检查点表与清理索引；重复升级保留已有结果。批量消息每行一个 Telegram 链接，一次最多 20 项，使用现有持久更新队列处理，无需新增 worker 服务。详见[私聊批量收录](bot-interaction-policy.md#私聊批量收录)。

## Webhook 队列巡检

上线前确认已执行 `034_bot_update_queue_scale`，旧安装请先执行 `migrate`。队列依赖 `026` 和 `034` 的索引。每个机器人统一发现可领取的会话，8 个消费者分群处理。同群始终检查正在运行的租约和最早待处理消息；遇到锁争用、延迟重试时只让该群等待。不要用清空队列、批量改为 `done` 或删除 Webhook 的办法处理积压。

`all` 模式下 `/healthz` 只检查进程、数据库和队列监控线程是否存活；队列拥堵不会让 aaPanel 将进程判死并反复重启。队列 SLO 状态单独写入 `Bot queue monitor` 日志，每 15 秒采样。`congestion=healthy|congested|critical|unknown` 是拥堵状态，`oldest_pending_age_s` 根据最早待处理记录的 `created_at` 计算，即使仍持续处理也会在 30 秒后标记拥堵、120 秒后标记严重；`pending_due_sample_capped`、`expired_lease_sample_capped` 是有明确上限的样本数量，不是队列总量；`oldest_due_s` 是到期时间年龄而不是入队年龄；`last_15s_ok`、`failed`、`claim_errors`、`finish_errors` 为上一采样周期计数。`botQueueCongestionStatus()` 为后续独立队列 readiness/管理接口提供状态快照；当前以日志观察拥堵，不能将该状态复用为 aaPanel liveness 检查。`Bot group start` 的 `sent=true` 表示 Telegram 已接受群面板发送请求。HTTP 200 或队列 `done` 本身不代表回复成功。

队列年龄使用 `idx_bot_update_pending_age(bot_id,state,created_at,id)` 做覆盖索引单行定位，探测不对百万级队列表执行无界 `COUNT` 或 `GROUP BY`。`035_bot_update_priority_lane` 会让后台数据库升级页显示待升级状态；升级会幂等补齐队列索引，旧安装请在重启服务前运行 `migrate` 或点击后台「数据库升级」。首次创建仍需按表规模预留 MySQL 在线 DDL 时间和磁盘空间。

机器人连接页的队列数量是有界样本，不是精确总数；超过 1000 条时显示 `1000+`。数据库探测失败或超时会显示 `—`，不会误报为零。

Telegram 接收器和更新队列使用监督循环。遇到数据库短暂不可用、启动锁交接、网络异常或后台协程 panic 时，会保留 HTTP 服务并按 1、2、4…最多 30 秒退避自动拉起；不会因为一次接收异常直接停止整站。后台「机器人连接」中的“进程运行中”与“Telegram 接收健康”是两个独立指标，排查时必须同时确认。
