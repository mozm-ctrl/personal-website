# 本地干跑示例输出（规则分类 heuristic，未配置模型 Key）
# 命令：(cd scripts/release-summary && go build -o /tmp/release-summary .) && /tmp/release-summary dry-run --from HEAD~10 --to HEAD --branch main --mentions zhangsan
# 对应仓库 personal-website 的 80ea027..0650489 区间，生成时间 2026-12-25

## 🚀 发版总结 v2026.12.25-6d0c167

> 版本：v2026.12.25-6d0c167
> 时间：2026-12-25 15:14 (UTC+08:00)
> 分支：main
> 区间：e625430 → 6d0c167（10 个提交）

**✨ 新功能**
- search-chat widget: add Chinese usage guide (使用说明.md)
- search-chat widget: usage guide covers Go only, add advantages

**⚡ 优化**
- search-chat widget: per-user auth and billing via site account system
- search-chat widget: price web searches per engine
- search-chat widget: allow charging only for paid search engines
- search-chat widget: simplify usage guide
- search-chat widget: usage guide adds drawbacks and visitor steps
- search-chat widget: shorten drawbacks in usage guide
- release-summary: 发版内容 AI 自动总结推送（GitLab / Gitea 入口 + 核心脚本 + 文档 + 测试）
- release-summary: 使用说明写明去重的适用范围

**🐛 修复**
- 无

**📦 涉及模块 / 影响范围**
- search-chat（12 个文件，+1529 / -31）
- scripts（6 个文件，+2892 / -0）
- (根目录)（2 个文件，+48 / -0）
- hooks（1 个文件，+119 / -0）


<@zhangsan>