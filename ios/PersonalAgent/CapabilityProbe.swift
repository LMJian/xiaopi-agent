import CoreLocation
import CryptoKit
import EventKit
import HealthKit
import Identity
import SwiftUI
import UIKit
import UserNotifications

@MainActor
final class CapabilityProbe: NSObject, UIApplicationDelegate, @preconcurrency CLLocationManagerDelegate, @preconcurrency UNUserNotificationCenterDelegate, ObservableObject {
    let identity = IdentityStore()
    lazy var deviceRules = DeviceRules(identity: identity)
    @Published var notificationTarget: NotificationTarget?
    @Published private(set) var businessNotifications = false
    private var pendingPushToken: Data?
    private var pushAccount: UUID?
    @Published private(set) var entries: [String] = []
    private let health = HKHealthStore()
    private let calendar = EKEventStore()
    private let location = CLLocationManager()
    private let defaults = UserDefaults.standard
    private let regionID = "m0-test-region"
    private var observer: HKObserverQuery?
    private var phase = "启动"
    private var calendarRunning = false
    private var healthRegistrationRunning = false
    private var laterDisableHealth = false
    private var locating = false
    private var steps: HKQuantityType? { HKQuantityType.quantityType(forIdentifier: .stepCount) }

    func application(_ application: UIApplication,
                     didFinishLaunchingWithOptions options: [UIApplication.LaunchOptionsKey: Any]? = nil) -> Bool {
        entries = defaults.stringArray(forKey: "capability-journal") ?? []
        // The manager is created on the main run loop and delivers its delegate callbacks there.
        location.delegate = self
        UNUserNotificationCenter.current().delegate = self
        record("App 启动")
        if options?[.location] != nil { record("系统因位置事件启动 App") }
        if defaults.bool(forKey: "observe-steps"), let steps, HKHealthStore.isHealthDataAvailable() {
            startObserver(steps)
        }
        // A background launch can deliver a health or location event before any scene exists.
        if application.applicationState == .background { Task { await deviceRules.activate() } }
        return true
    }

    func recordPhase(_ newPhase: ScenePhase) {
        switch newPhase {
        case .active:
            phase = "前台"
        case .inactive: phase = "非活跃"
        case .background:
            phase = "后台"
            deviceRules.pauseRetries()
        @unknown default: phase = "未知状态"
        }
        record("App 状态变化")
    }

    private func record(_ message: String) {
        let date = Date().ISO8601Format()
        entries.insert("\(date) · \(phase) · PID \(ProcessInfo.processInfo.processIdentifier) · \(message)", at: 0)
        if entries.count > 80 { entries.removeLast(entries.count - 80) }
        defaults.set(entries, forKey: "capability-journal")
    }

    func clearJournal() {
        entries = []
        defaults.removeObject(forKey: "capability-journal")
    }

    private func describe(_ error: any Error) -> String {
        let value = error as NSError
        return "\(value.domain)/\(value.code)"
    }

    func enableSteps() async {
        guard !healthRegistrationRunning else { return }
        guard phase == "前台", HKHealthStore.isHealthDataAvailable(), let steps else {
            record("健康读取当前不可用")
            return
        }
        healthRegistrationRunning = true
        defer {
            healthRegistrationRunning = false
            if laterDisableHealth {
                laterDisableHealth = false
                Task { await disableSteps() }
            }
        }
        do {
            try await health.requestAuthorization(toShare: [], read: [steps])
            record("健康授权请求完成")
            startObserver(steps)
            try await health.enableBackgroundDelivery(for: steps, frequency: .hourly)
            defaults.set(true, forKey: "observe-steps")
            record("健康后台投递登记成功")
        } catch {
            record("健康授权或后台登记失败（\(describe(error))）")
        }
        await readSteps()
    }

    func disableSteps() async {
        if healthRegistrationRunning {
            laterDisableHealth = true
            return
        }
        guard let steps else { return }
        defaults.removeObject(forKey: "observe-steps")
        if let observer {
            health.stop(observer)
            self.observer = nil
        }
        do {
            try await health.disableBackgroundDelivery(for: steps)
            record("健康后台投递已停止")
        } catch {
            record("停止健康后台投递失败（\(describe(error))）")
        }
    }

    private func startObserver(_ steps: HKQuantityType) {
        guard observer == nil else { return }
        let query = HKObserverQuery(sampleType: steps, predicate: nil) { [weak self] _, completion, error in
            Task { @MainActor in
                defer { completion() }
                guard let self, self.observer != nil else { return }
                if let error {
                    self.record("健康观察回调失败（\(self.describe(error))）")
                    return
                }
                self.record("收到健康观察回调")
                await self.readSteps()
            }
        }
        observer = query
        health.execute(query)
        record("健康观察查询已启动")
    }

    func readSteps() async {
        guard HKHealthStore.isHealthDataAvailable(), let steps else {
            record("健康读取当前不可用")
            return
        }
        let now = Date()
        let start = Calendar.current.startOfDay(for: now)
        let range = HKQuery.predicateForSamples(withStart: start, end: now)
        let descriptor = HKStatisticsQueryDescriptor(predicate: .quantitySample(type: steps, predicate: range),
                                                     options: .cumulativeSum)
        do {
            let result = try await descriptor.result(for: health)
            if result?.sumQuantity() != nil {
                record("读取到今天的步数")
            } else {
                record("今天暂无可见步数，可检查健康权限设置")
            }
        } catch {
            record("步数读取失败（\(describe(error))）")
        }
    }

    func askLocation() {
        guard phase == "前台" else { return }
        switch location.authorizationStatus {
        case .notDetermined: location.requestWhenInUseAuthorization()
        case .authorizedWhenInUse: location.requestAlwaysAuthorization()
        default: locationManagerDidChangeAuthorization(location)
        }
    }

    func registerRegion() {
        guard phase == "前台", location.authorizationStatus == .authorizedAlways,
              CLLocationManager.isMonitoringAvailable(for: CLCircularRegion.self) else {
            record("围栏登记需要可用的区域监测和始终定位权限")
            return
        }
        guard !locating else { return }
        locating = true
        location.desiredAccuracy = kCLLocationAccuracyHundredMeters
        location.requestLocation()
    }

    func stopRegion() {
        locating = false
        for region in location.monitoredRegions where region.identifier == regionID {
            location.stopMonitoring(for: region)
        }
        record("已停止测试围栏")
    }

    func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
        record("定位权限状态 \(manager.authorizationStatus.rawValue)")
        if manager.authorizationStatus == .denied || manager.authorizationStatus == .restricted {
            stopRegion()
        }
    }

    func locationManager(_ manager: CLLocationManager, didUpdateLocations locations: [CLLocation]) {
        guard locating else { return }
        locating = false
        guard manager.authorizationStatus == .authorizedAlways,
              let coordinate = locations.last?.coordinate, manager.maximumRegionMonitoringDistance > 0 else {
            record("没有可用于登记围栏的定位")
            return
        }
        let radius = min(200, manager.maximumRegionMonitoringDistance)
        let region = CLCircularRegion(center: coordinate, radius: radius, identifier: regionID)
        region.notifyOnEntry = true
        region.notifyOnExit = true
        manager.startMonitoring(for: region)
    }

    func locationManager(_ manager: CLLocationManager, didFailWithError error: any Error) {
        locating = false
        record("定位失败（\(describe(error))）")
    }

    func locationManager(_ manager: CLLocationManager, didStartMonitoringFor region: CLRegion) {
        guard region.identifier == regionID else { return }
        record("系统确认围栏已登记")
    }

    func locationManager(_ manager: CLLocationManager, monitoringDidFailFor region: CLRegion?, withError error: any Error) {
        record("围栏登记或监测失败（\(describe(error))）")
    }

    func locationManager(_ manager: CLLocationManager, didEnterRegion region: CLRegion) {
        if region.identifier == regionID { record("收到进入围栏事件") }
    }

    func locationManager(_ manager: CLLocationManager, didExitRegion region: CLRegion) {
        if region.identifier == regionID { record("收到离开围栏事件") }
    }

    func writeCalendarEvent() async {
        guard phase == "前台", !calendarRunning else { return }
        calendarRunning = true
        defer { calendarRunning = false }
        do {
            guard try await calendar.requestWriteOnlyAccessToEvents() else {
                record("日历写入权限未授予")
                return
            }
            guard UIApplication.shared.applicationState == .active else {
                record("回到前台后再确认写入测试日程")
                return
            }
            guard let target = calendar.defaultCalendarForNewEvents else {
                record("没有可写的默认日历")
                return
            }
            let event = EKEvent(eventStore: calendar)
            event.calendar = target
            event.title = "小皮验收测试"
            event.startDate = Date().addingTimeInterval(3600)
            event.endDate = event.startDate.addingTimeInterval(300)
            try calendar.save(event, span: .thisEvent)
            record("测试日程已写入默认日历")
        } catch {
            record("日历授权或写入失败（\(describe(error))）")
        }
    }

    func registerPush() async {
        guard phase == "前台" else { return }
        do {
            let granted = try await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .badge, .sound])
            record(granted ? "通知展示权限已授予" : "通知展示权限未授予")
            if granted {
                if let pushAccount {
                    businessNotifications = true
                    defaults.set(true, forKey: notificationPreference(pushAccount))
                }
                UIApplication.shared.registerForRemoteNotifications()
            }
        } catch {
            record("通知授权请求失败（\(describe(error))）")
        }
    }

    func application(_ application: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken token: Data) {
        record("APNs 注册成功，系统返回设备 token")
        if pushAccount != nil && businessNotifications {
            pendingPushToken = token
            Task { await uploadPushToken() }
        }
    }

    func bindNotifications() {
        let user = identity.snapshot?.userID
        if user != pushAccount {
            pendingPushToken = nil
            if pushAccount != nil { notificationTarget = nil }
        }
        pushAccount = user
        if user != nil {
            Task {
                await ApprovalFollowup.reconcile(identity)
                #if UI_TESTING
                if ProcessInfo.processInfo.arguments.contains("--ui-open-pending-approval") {
                    let pending = await UNUserNotificationCenter.current().pendingNotificationRequests().filter {
                        $0.identifier.hasPrefix(ApprovalFollowup.prefix)
                    }
                    if pending.count == 1, let request = pending.first { receiveNotification(request) }
                }
                #endif
            }
        } else if !identity.hasStoredSession {
            Task { await ApprovalFollowup.clear() }
        }
        businessNotifications = user.map { defaults.bool(forKey: notificationPreference($0)) } ?? false
        guard let user else { return }
        if !businessNotifications && defaults.object(forKey: notificationPreference(user)) != nil {
            Task { await removePushToken() }
            return
        }
        guard businessNotifications else { return }
        Task {
            await uploadPushToken()
            if await UNUserNotificationCenter.current().notificationSettings().authorizationStatus == .authorized {
                UIApplication.shared.registerForRemoteNotifications()
            }
        }
    }

    func stopNotifications() {
        Task { await ApprovalFollowup.clear() }
        pendingPushToken = nil
        notificationTarget = nil
        pushAccount = nil
        businessNotifications = false
        UIApplication.shared.unregisterForRemoteNotifications()
    }

    private func notificationPreference(_ user: UUID) -> String {
        "result-notifications." + user.uuidString.lowercased()
    }

    func disableResultNotifications() async {
        await ApprovalFollowup.clear()
        if let pushAccount { defaults.set(false, forKey: notificationPreference(pushAccount)) }
        businessNotifications = false
        pendingPushToken = nil
        UIApplication.shared.unregisterForRemoteNotifications()
        await removePushToken()
    }

    private func removePushToken() async {
        guard !businessNotifications, let state = identity.snapshot,
              state.userID == pushAccount, let device = state.deviceID else { return }
        do {
            _ = try await identity.productRequest("PATCH", "v1/devices/" + device.uuidString.lowercased() + "/notification-token",
                payload: productBody(["token": "", "environment": "sandbox", "app_version": "1"]), device: true)
        } catch { record("通知停用待同步") }
    }

    private func uploadPushToken() async {
        guard businessNotifications, let pendingPushToken, let state = identity.snapshot, state.userID == pushAccount,
              let device = state.deviceID else { return }
        let token = pendingPushToken.map { String(format: "%02x", $0) }.joined()
        let entitlement = Bundle.main.object(forInfoDictionaryKey: "PersonalAgentAPNSEnvironment") as? String
        let environment = entitlement == "production" ? "production" : "sandbox"
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String ?? "1"
        do {
            _ = try await identity.productRequest("PATCH", "v1/devices/" + device.uuidString.lowercased() + "/notification-token",
                payload: productBody(["token": token, "environment": environment, "app_version": version]), device: true)
            if self.pendingPushToken == pendingPushToken && state.userID == pushAccount { self.pendingPushToken = nil }
            if !businessNotifications && state.userID == pushAccount { await removePushToken() }
        } catch {
            record("APNs token 暂未同步")
        }
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse) async {
        receiveNotification(response.notification.request)
    }

    private func receiveNotification(_ request: UNNotificationRequest) {
        if let followup = ApprovalFollowup(request: request) {
            notificationTarget = .approval(followup)
            return
        }
        let info = request.content.userInfo
        guard let conversationValue = info["conversation_id"] as? String, let conversation = UUID(uuidString: conversationValue),
              let messageValue = info["message_id"] as? String, let message = UUID(uuidString: messageValue) else { return }
        notificationTarget = .message(MessageLocator(conversation: conversation, message: message))
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification) async -> UNNotificationPresentationOptions {
        guard let reminder = ApprovalFollowup(request: notification.request),
              let items = try? await ApprovalFollowup.current([reminder], identity: identity),
              items[reminder.approval] != nil,
              let quiet = try? await ApprovalFollowup.quietHours(identity), !quiet.contains(.now) else { return [] }
        return [.banner, .sound]
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: any Error) {
        record("APNs 注册失败（\(describe(error))）")
    }
}

enum NotificationTarget: Identifiable {
    case message(MessageLocator)
    case approval(ApprovalFollowup)

    var id: String {
        switch self {
        case .message(let value): value.message.uuidString
        case .approval(let value): value.identifier
        }
    }
}

// The system notification queue is the only durable copy of this locator.
// No title, proposed instruction, calendar content or host URL goes on the lock screen.
struct ApprovalFollowup: Codable {
    static let prefix = "xiaopi.approval."
    let scope: String
    let approval: UUID
    let operation: UUID
    let version: Int64
    let expiresAtMs: Int64
    var identifier: String { Self.prefix + scope + "." + approval.uuidString }

    @MainActor private static func scope(_ identity: IdentityStore) -> String? {
        guard let owner = identity.snapshot, let device = owner.deviceID,
              let stored = try? identity.cachedDeviceForLocalRules(), stored.userID == owner.userID,
              stored.deviceID == device else { return nil }
        let namespace = identity.localProductDirectory(owner.userID).lastPathComponent + device.uuidString
        return SHA256.hash(data: Data(namespace.utf8)).map { String(format: "%02x", $0) }.joined()
    }

    @MainActor init?(_ item: PendingApproval, identity: IdentityStore) {
        guard let scope = Self.scope(identity), item.originDeviceId == identity.snapshot?.deviceID,
              item.state == "pending", item.supported else { return nil }
        self.scope = scope
        approval = item.id
        operation = item.operationId
        version = item.version
        expiresAtMs = item.expiresAtMs
    }

    init?(request: UNNotificationRequest) {
        guard request.identifier.hasPrefix(Self.prefix), request.trigger is UNTimeIntervalNotificationTrigger,
              let data = request.content.userInfo["approval"] as? Data,
              let item = try? JSONDecoder().decode(Self.self, from: data), request.identifier == item.identifier else { return nil }
        self = item
    }

    @MainActor static func quietHours(_ identity: IdentityStore) async throws -> NotificationQuietHours {
        struct Page: Decodable { let items: [NotificationQuietHours] }
        let data = try await identity.productRequest("GET", "v1/proactive-topics")
        guard let settings = try productDecode(Page.self, from: data).items.first else { throw IdentityError.response }
        return settings
    }

    // One paginated scan for all scheduled approvals, including those past the first page.
    @MainActor static func current(_ targets: [Self], identity: IdentityStore) async throws -> [UUID: PendingApproval] {
        guard let owner = scope(identity) else { return [:] }
        let live = targets.filter { $0.scope == owner && $0.expiresAtMs > Date.now.timeIntervalSince1970.milliseconds }
        guard !live.isEmpty else { return [:] }
        var found: [UUID: PendingApproval] = [:]
        var cursor: String?
        repeat {
            try Task.checkCancellation()
            let path = "v1/approvals?state=pending" + (cursor.map { "&cursor=" + $0 } ?? "")
            let data = try await identity.productRequest("GET", path)
            let page = try productDecode(PermissionPage.self, from: data)
            for item in page.items where item.state == "pending" && item.supported && item.originDeviceId == identity.snapshot?.deviceID {
                if live.contains(where: { $0.approval == item.id && $0.operation == item.operationId &&
                                           $0.version == item.version && $0.expiresAtMs == item.expiresAtMs }) {
                    found[item.id] = item
                }
            }
            if let next = page.nextCursor, next == cursor { throw IdentityError.response }
            cursor = page.nextCursor
        } while cursor != nil && found.count < live.count
        return scope(identity) == owner ? found : [:]
    }

    @MainActor func schedule(_ identity: IdentityStore) async throws -> String {
        let center = UNUserNotificationCenter.current()
        let settings = await center.notificationSettings()
        if settings.authorizationStatus == .notDetermined {
            _ = try await center.requestAuthorization(options: [.alert, .sound])
        }
        let granted = await center.notificationSettings()
        guard granted.authorizationStatus == .authorized && granted.alertSetting == .enabled else {
            return "无法显示提醒。请在系统设置中允许小皮发送通知并显示提醒。"
        }
        let quiet = try await Self.quietHours(identity)
        guard try await Self.current([self], identity: identity)[approval] != nil else { return "审批已处理、已失效或所属设备已变化。请刷新。" }
        let fire = Date.now.addingTimeInterval(60)
        guard fire.timeIntervalSince1970.milliseconds < expiresAtMs else { return "距审批截止不足一分钟，请现在处理。" }
        guard !quiet.contains(fire) else { return "提醒时间位于静默时段，本次未设置提醒。审批截止时间不变。" }
        let content = UNMutableNotificationContent()
        content.title = "小皮"
        content.body = "有一项操作等你确认，请打开小皮查看。"
        content.sound = .default
        content.userInfo = ["approval": try JSONEncoder().encode(self)]
        let request = UNNotificationRequest(identifier: identifier, content: content,
            trigger: UNTimeIntervalNotificationTrigger(timeInterval: 60, repeats: false))
        try await center.add(request)
        guard Self.scope(identity) == scope else {
            Self.removeIdentifiers([identifier])
            return "账号已变化，提醒已取消。"
        }
        return "已设置 1 分钟后提醒，审批截止时间不变。"
    }

    private static func removeIdentifiers(_ ids: [String]) {
        guard !ids.isEmpty else { return }
        let center = UNUserNotificationCenter.current()
        center.removePendingNotificationRequests(withIdentifiers: ids)
        center.removeDeliveredNotifications(withIdentifiers: ids)
    }

    @MainActor static func remove(_ approval: UUID, identity: IdentityStore) {
        guard let owner = scope(identity) else { return }
        removeIdentifiers([prefix + owner + "." + approval.uuidString])
    }

    private static func notifications() async -> [UNNotificationRequest] {
        let center = UNUserNotificationCenter.current()
        let pending = await center.pendingNotificationRequests()
        let delivered = await center.deliveredNotifications().map(\.request)
        return (pending + delivered).filter { $0.identifier.hasPrefix(prefix) }
    }

    static func clear() async {
        removeIdentifiers(await notifications().map(\.identifier))
    }

    @MainActor static func reconcile(_ identity: IdentityStore) async {
        let requests = await notifications()
        guard !requests.isEmpty, let owner = scope(identity) else { return }
        let settings = await UNUserNotificationCenter.current().notificationSettings()
        guard settings.authorizationStatus == .authorized && settings.alertSetting == .enabled else {
            removeIdentifiers(requests.map(\.identifier))
            return
        }
        let candidates = requests.compactMap { ApprovalFollowup(request: $0) }
        let live = candidates.filter { $0.scope == owner && $0.expiresAtMs > Date.now.timeIntervalSince1970.milliseconds }
        removeIdentifiers(candidates.filter { $0.scope != owner || $0.expiresAtMs <= Date.now.timeIntervalSince1970.milliseconds }.map(\.identifier))
        guard !live.isEmpty, let fresh = try? await current(live, identity: identity), scope(identity) == owner else { return }
        removeIdentifiers(live.filter { fresh[$0.approval] == nil }.map(\.identifier))
        if let quiet = try? await quietHours(identity) {
            removeIdentifiers(requests.filter { request in
                guard let date = (request.trigger as? UNTimeIntervalNotificationTrigger)?.nextTriggerDate() else { return false }
                return quiet.contains(date)
            }.map(\.identifier))
        }
    }
}
