# 小皮 iOS

SwiftUI 客户端的最低部署版本为 iOS 17。Xcode 工程使用同目录的 Swift Package，依赖 Apple 系统框架。后端使用聚合仓里的单个 Go 服务。

```sh
python3 scripts/check-m0-ios.py
```

从仓库根目录运行。检查启动独立的临时 PostgreSQL 和真实 Hertz，创建合成账号，使用 Swift 客户端完成登录、Ed25519 签名注册、续发、恢复待撤销状态和退出。Swift 测试替换了凭证存储，iPhone Keychain 冷启动需要另行验证。检查还构建模拟器 Debug 和无签名的真机 Release。需要 Xcode 与本机 PostgreSQL 17 命令行工具，可用 `PG_BIN` 指定目录。

## 模拟器开发

按 [本地启动说明](../README.md#在本地启动)运行 Go 服务并创建账号。在 Xcode 打开 `ios/PersonalAgent.xcodeproj`，选择 `PersonalAgent` scheme 和已安装的 iPhone 模拟器。运行 Debug 后，在 App 中填写 `http://127.0.0.1:8080` 和该账号。

## 界面与端到端验证

客户端按对话、任务、建议、我的组织业务入口，页面预览见仓库根目录的 [界面预览](../README.md#界面预览)。任务详情和建议、记忆来源均可进入相关对话。

```sh
python3 scripts/check-ui.py
```

从仓库根目录运行。脚本创建隔离数据库与临时 iPhone 18 Pro / iOS 27.2 模拟器，运行 `PersonalAgentUITests`，结束时清理服务和模拟器。需要已安装对应 Xcode Simulator 运行时，也可用 `PG_BIN` 指向 PostgreSQL 17 工具目录。

三条用例覆盖聊天、记忆、任务管理、建议反馈和撤权、日历审批与结果核对、离线恢复、模拟器 Keychain 冷启动、EventKit 写入回传和合成账号删除。新增回归会从任务详情打开相关对话，再新建会话、发送消息，并在冷启动后补读持久结果。测试使用真实 App、Hertz、Worker 和 PostgreSQL，模型 HTTP 响应为确定性替身。截图和测试结果保存在 `.artifacts/current/ui/` 的 `.xcresult` 中。

## 真机签名和运行

准备个人 Apple Developer Team 下的 App ID、开发证书和包含目标设备的开发描述文件，启用 Sign in with Apple、HealthKit、HealthKit Background Delivery 与 Push Notifications。当前 Bundle ID 为 `app.personalagent.ios.bp5264ss8h`，Apple 登录的服务端 APPLE_CLIENT_ID 与签名 App ID 必须一致。推送签名开发环境使用 Debug，分发签名生产环境使用 Release。

```sh
xcodebuild -project ios/PersonalAgent.xcodeproj -scheme PersonalAgent \
  -configuration Debug -destination 'generic/platform=iOS' \
  -derivedDataPath ios/DerivedData/device-signed \
  DEVELOPMENT_TEAM=PERSONAL_TEAM_ID PRODUCT_BUNDLE_IDENTIFIER=PERSONAL_BUNDLE_ID \
  CODE_SIGN_STYLE=Manual PROVISIONING_PROFILE_SPECIFIER='PERSONAL_DEV_PROFILE' build
```

通过本人掌控、设备信任的 HTTPS 地址访问 G02。点击“通过 Apple 继续”完成系统授权，首次登录会自动创建账号。已登录的未绑定账号可在服务设置中主动连接 Apple。应用的 Release 只接受 HTTPS，Debug 允许本机回环 HTTP 进行开发联调。认证请求拒绝重定向，使用系统 TLS 校验。客户端发送自己的 X-Request-ID，若服务端返回其关联 ID，错误界面会展示该值。待撤销请求会保留原客户端 ID，重试状态保存在 Keychain。

凭证与 Ed25519 私钥存入当前设备的 Keychain，使用首次解锁后可用、仅本机的可访问级别。账号从 Keychain 恢复后会重新核验设备版本和状态。断网退出会立即停止使用本地凭证并保留撤销请求，恢复网络后重发；若用户会话已经失效，客户端会清理本地凭证，此时需用有效会话另行确认服务端设备状态。

完整真机步骤、验收证据和未验证条件见 [I01/I02 验收](../docs/m0-ios-acceptance.md)。
