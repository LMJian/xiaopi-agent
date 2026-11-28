# M0 iOS I01/I02 验收记录

2026-11-28。应用最低部署版本 iOS 17。本机 Xcode 27.2 可编译 iOS 应用，已识别一台 iOS 27.2 iPhone。目标 app 的 HealthKit、后台投递和 APNs 开发描述文件是签名和真机检查的前置条件。当前本机描述文件没有这组能力。最低版本的实机证据需要 iOS 17 设备。

| 验收项 | 当前证据 | 安装后需观察 |
| --- | --- | --- |
| I01 G02 登录与签名注册 | 在真实 Hertz/PostgreSQL 上用 Swift 客户端验证登录、同安装实例、Ed25519、短凭证轮换、待撤销状态恢复和旧凭证失效。恢复测试复用测试存储并重建应用状态 | 用个人 HTTPS 地址登录，前台确认设备 ID，终止并重开后仍为同一设备。测试断网退出、重开、联网同步。旧凭证失效后重新登录 |
| I01 真机 Keychain | 系统 Keychain 实现已纳入 App，待签名上机 | 检查重启及首次解锁前后的可用性，确认会话与设备凭证不因断网或 App 终止而恢复使用 |
| I02 HealthKit | 步数读取与 observer 已接入，后台投递失败会报告，空读数显示暂无可见。真机待验 | 在授权和拒绝时分别读取。在 Health App 录入合成步数，分别在前台、退到后台、重启并首次解锁后查看观察回调。记录登记、回调、App 状态和时间，不以登记成功推断后台实际投递 |
| I02 定位 | 两段授权、当前位置登记、区域回调与失败记录已接入。真机待验 | 先授权使用期间，再申请始终定位，登记约 200 米围栏。实际出入后观察事件；分别测试前台、后台、系统重启，以及撤权后行为。记录系统确认登记与实际事件到达 |
| I02 EventKit | 只写权限与显式测试写入已接入。真机待验 | 拒绝时确认无新增条目；允许后在默认日历确认测试标题和时间，核对后删除测试条目 |
| I02 APNs 签名 | 开发和分发 entitlement 配置已接入，个人签名能力和回调待验 | 检查签名后的 `aps-environment`，在真机点击检查 APNs，分别记录展示权限决定和系统 token 回调。结果消息投递属于 I11 |

真机操作集中在 App 的「端侧能力测试」。导出的最近 80 条记录含时间、进程 ID、系统回调或错误码，便于区分前台、后台及重启后的行为。记录只留在本机，导出由操作者触发。观察步数时只记录是否可见，不记录数值。围栏使用当前位置，日志不记录坐标。APNs 仅记录是否收到 token。

Apple 说明后台健康查询应在真机测试，并在 App 启动时恢复 observer。定位应分别观察授权等级以及实际区域事件。日历试验只申请创建事件需要的写权限。 [HealthKit Observer](https://developer.apple.com/documentation/healthkit/executing-observer-queries) · [Core Location 授权](https://developer.apple.com/documentation/corelocation/requesting-authorization-to-use-location-services) · [EventKit 写权限](https://developer.apple.com/documentation/eventkit/ekeventstore/requestwriteonlyaccesstoevents%28completion%3A%29)

本轮 Harness 任务为 `m0-ios`。验证命令和签名步骤见 [iOS README](../ios/README.md)。
