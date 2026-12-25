# 本地干跑示例输出（规则分类 heuristic，未配置模型 Key）
# 命令：python3 scripts/release-summary/release_summary.py dry-run --from HEAD~10 --to HEAD --branch main --mentions zhangsan
# 对应仓库 personal-website 的 80ea027..0650489 区间，生成时间 2026-12-25

## 🚀 发版总结 v2026.12.25-0650489

> 版本：v2026.12.25-0650489
> 时间：2026-12-25 14:31 (UTC+08:00)
> 分支：main
> 区间：80ea027 → 0650489（10 个提交）

**✨ 新功能**
- search-chat: add Go version of local search chat with web mode
- search-chat: add embeddable chat widget with web search (widget/)
- search-chat widget: add Chinese usage guide (使用说明.md)
- search-chat widget: usage guide covers Go only, add advantages

**⚡ 优化**
- search-chat widget: per-user auth and billing via site account system
- search-chat widget: price web searches per engine
- search-chat widget: allow charging only for paid search engines
- search-chat widget: simplify usage guide
- search-chat widget: usage guide adds drawbacks and visitor steps
- search-chat widget: shorten drawbacks in usage guide

**🐛 修复**
- 无

**📦 涉及模块 / 影响范围**
- search-chat（32 个文件，+4544 / -0）


<@zhangsan>
