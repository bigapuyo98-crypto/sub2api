# Sub2API 价卡来源与更新验收

`model_prices_and_context_window.json` 是随镜像发布的**内置补缺价表**，不是生产实例的完整实时价表。金额以美元计，单位看字段：`input_cost_per_token` 按 token，`input_cost_per_image` 按张，`input_cost_per_audio_per_second` 按秒。不要用一次远程下载覆盖此文件，否则会丢失 fork 维护的模型和别名。

## 金额与加载顺序

- 以厂商官方资料核价：[Google Gemini](https://aistudio.google.com/docs/pricing)、[OpenAI](https://developers.openai.com/api/docs/pricing)、[Anthropic](https://platform.claude.com/docs/en/about-claude/pricing)。记录模型、计价档、核价日期和单位。
- 2026-11-26 核对了 [`gemini-4-neon` 的官方价](https://aistudio.google.com/docs/pricing#gemini-4-neon)：每百万 token 的输入、输出、缓存读取分别为 Standard **$3 / $15 / $0.15**，Priority **$5.40 / $27 / $0.27**。本部署的 `gemini-4-neon-xhigh` 使用同一张价卡；`xhigh` 是推理深度，不是 Priority。
- 实例默认同步 [Wei-Shaw/model-price-repo](https://github.com/Wei-Shaw/model-price-repo)，在 `/app/data/model_pricing.json` 缓存目录。该仓库[筛选 LiteLLM 键名并合入别名和自定义价](https://github.com/Wei-Shaw/model-price-repo/blob/main/config.json)，不保证与厂商发布同步。
- 远端目录缺少某个模型时，服务从镜像的 `/app/resources/model-pricing/model_prices_and_context_window.json` 补入。已配置的 `pricing.override_file` 优先级最高，可以新增模型或按字段覆盖价格；数据卷中保留的旧覆盖会继续生效。不要直接修改自动同步的缓存。加载实现见 [`PricingService.buildPricingData`](../../internal/service/pricing_service.go)。

## 每次更新 Sub2API

1. 核对最新 OpenAI、Anthropic、Google 型号（优先 Gemini）和实际对外使用的别名。对比官方价、远端目录、本文件和部署的持久化覆盖；只有缺价或费率不符才改。官方注明促销截止日期的费率，到期需重新核价。
2. 将经核实的补缺项纳入本文件。跑 `python -m unittest discover -s .github/release-tools -p 'test_release_matrix.py'`（仓库根目录，Linux CI 环境）。`release-helpers` 测试核对 amd64、arm64 构建上下文中的完整价表，以及 Neon 两个名称的 Standard/Priority 单价。以后新增补缺项，同步增加对应验收。
3. 发布时按新镜像的不可变 digest 核查 `/app/resources/model-pricing/model_prices_and_context_window.json` 是否含所需价卡。部署后核对各端持久化 override 和有效价格；有真实新账单再对账，不自动追扣历史。

普通分支推送只跑 CI。用 `v*` 版本标签或对已有标签手动运行 `Release` 将 amd64、arm64 双架构镜像推送到 GHCR，让 `ghcr.io/bigapuyo98-crypto/sub2api:latest` 指向新版。

本机、Mac mini（`launchd: local.sub2api.daily-update`）和腾讯云硅谷（`systemd: sub2api-daily-update.timer`）每天北京时间 **03:00 各自检查一次**，不互相等待。[更新脚本](../../../deploy/daily-image-update.sh) 比较正在运行的镜像与拉取结果；相同就退出，不同才用原 Compose 配置重建 `sub2api` 并等健康检查，不更新数据库或 Redis。仓库默认 Compose 仍用官方镜像，不会替未启用任务的其他机器自动更新。
