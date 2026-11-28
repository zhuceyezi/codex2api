# Codex2API Usage

Codex 在本地执行时，插件把模型用量同步到自己的 codex2api 后台。它支持 Windows 和 Linux 的 x64、ARM64 版本。Codex 触发 hook 时才会运行采集程序，关掉 Codex 后没有后台进程。

## 配置

1. 先用包含相同上报协议的源码构建并更新 codex2api，再升级客户端。在服务端设置 `CODEX_LOCAL_USAGE_TOKEN`，例如用 `openssl rand -hex 32` 生成专用密钥，然后重启。上报地址是 `https://你的-codex2api/api/codex-usage/reports`。
2. 解压插件包，或在仓库根目录运行 `sh plugins/build-usage-marketplace.sh /path/to/new-marketplace` 构建本地市场目录。用 Codex CLI 注册该目录并安装插件。

   ```sh
   codex plugin marketplace add "/path/to/marketplace"
   codex plugin add codex2api-usage@codex2api-local
   ```

3. 在运行 Codex 的每台机器上，把以下内容保存为 `$CODEX_HOME/codex2api-usage.json`。默认 Linux 路径是 `~/.codex/codex2api-usage.json`，Windows 是 `%USERPROFILE%\.codex\codex2api-usage.json`。把文件访问权限限定为自己的账户。远程连接或 WSL 使用实际运行 Codex 的环境里的配置。

   ```json
   {
     "endpoint": "https://你的-codex2api/api/codex-usage/reports",
     "token": "服务端配置的专用密钥"
   }
   ```

4. 在 Codex CLI 的 `/hooks` 或 Desktop 的「设置 → Hooks」审核并信任插件。运行一次 Codex，再到 codex2api 的「用量日志 → 高级筛选 → 端点」选择「Codex 本地上报」。

## 上报时机

`PostModelRequest` 把已完成且带 token 数据的模型请求先写入本机队列，再立即尝试发送。每批优先发送这笔新记录，最多附带 31 条待发记录。单次网络请求最多等待 800 毫秒。未收到服务端确认的记录留在本机，下一次请求、启动或退出 Codex 时尝试补发。

上报包含事件 ID、模型请求结束时的时间、模型和 token 数。补发沿用原时间，在用量日志里按该时间排序，并归到对应的统计时段。服务端按 ID 去重。客户端上报不携带 API Key 或计费金额。服务端可用 `STREAM_USAGE_DEFAULT_API_KEY_ID` 关联实际 API Key，并用 `CODEX_LOCAL_USAGE_QUOTA_PLAN` 复用网关的套餐额度换算率与用量统计。远程接收需要 HTTPS，本机回环地址可使用 HTTP。切换网关环境时，在启动 Codex 的环境中设置 `CODEX_SKIP_USAGE_REPORT=1`，或使用一个未配置本插件的独立 `CODEX_HOME`，避免同时计入本地和网关用量。hook 事件里没有请求目标地址，插件依赖此配置区分直连和网关。

## 本地请求明细

上报会保留脱敏的会话、轮次、请求和响应标识。支持当次请求定位的 Codex 客户端也会上报本次新增的输入和回答。插件用 `PreModelRequest` 与 `PostModelRequest` 限定范围，按轮次和用量记录核对当次回复。旧轮次、系统指令、推理正文和认证头不在上报范围内。正文按网关的对话留存设置保存，用量页可通过「查看对话」打开。桌面端如缺少调用前边界，且提供了可核对的响应 ID，可按当前轮次和用量记录定位唯一的最终回答。缺少可靠匹配依据时只上报用量。

## 可选的周额度观测

只对明确用同一 ChatGPT 订阅额度的客户端共享一个随机 32 位小写十六进制 `quota_pool_id`，不要复用上报密钥或填入账号标识。仅使用网关的环境仍应设置 `CODEX_SKIP_USAGE_REPORT=1`。需要读取账户周额度快照的机器另设 `quota_codex_path` 指向实际 Codex CLI 的绝对路径。可显式调用 reporter 的 `sample` 子命令，通过 Codex 官方本地接口独立读取账户周额度，失败不会运行模型或回退到日志里的旧快照。采集配置不应自动推断不同机器是否同一账户。

周额度观测和估算是不同数据。只有同一额度池、同一重置周期并有足够可信区间时才可拟合；额度观测不当作某一条请求的精确扣减。缺少样本或覆盖不明时，不显示拟合比例。

### 在参与的设备上开启生成图上报
配置文件的 generated_images_since 设为上线时刻（RFC3339 UTC）后才会启用。
只上报已完成且能关联到同轮次同一调用的 PNG 生图结果。原参考图、工具代码、
本地路径不随附件上传；发送失败会有限重试。图片跟随管理员对话留存设置。
