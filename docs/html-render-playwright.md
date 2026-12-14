# HTML 渲染使用的 Playwright 资源

[浏览器安装器](../internal/services/html_render/browser_install.go) 定义 Playwright 版本及托管 Chromium 构建号。[injected.js](../internal/services/html_render/playwright/injected.js) 来自 `playwright-core@1.58.0` 包内的 `lib/generated/injectedScriptSource.js`，内容为解码后的 `source` 导出值。它在 Chromium 隔离环境中解析定位器并检查元素可见性。

升级时同步检查脚本来源、浏览器版本和构建号，以及随发布包分发的 [LICENSE](../internal/services/html_render/playwright/LICENSE) 与 [NOTICE](../internal/services/html_render/playwright/NOTICE)。
