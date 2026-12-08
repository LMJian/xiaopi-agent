import CoreLocation
import EventKit
import HealthKit
import Identity
import SwiftUI
import UIKit
import UserNotifications

@MainActor
final class CapabilityProbe: NSObject, UIApplicationDelegate, @preconcurrency CLLocationManagerDelegate, @preconcurrency UNUserNotificationCenterDelegate, ObservableObject {
    let deviceRules = DeviceRules()
    @Published var notificationTarget: MessageLocator?
    @Published private(set) var businessNotifications = false
    private var pendingPushToken: Data?
    private weak var activeIdentity: IdentityStore?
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
        Task { await deviceRules.activate() }
        return true
    }

    func recordPhase(_ newPhase: ScenePhase) {
        switch newPhase {
        case .active:
            phase = "前台"
            Task { await deviceRules.activate() }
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

    func bindNotifications(_ identity: IdentityStore) {
        let user = identity.snapshot?.userID
        if user != pushAccount {
            pendingPushToken = nil
            if pushAccount != nil { notificationTarget = nil }
        }
        pushAccount = user
        activeIdentity = identity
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
        pendingPushToken = nil
        notificationTarget = nil
        pushAccount = nil
        businessNotifications = false
        activeIdentity = nil
        UIApplication.shared.unregisterForRemoteNotifications()
    }

    private func notificationPreference(_ user: UUID) -> String {
        "result-notifications." + user.uuidString.lowercased()
    }

    func disableResultNotifications() async {
        if let pushAccount { defaults.set(false, forKey: notificationPreference(pushAccount)) }
        businessNotifications = false
        pendingPushToken = nil
        UIApplication.shared.unregisterForRemoteNotifications()
        await removePushToken()
    }

    private func removePushToken() async {
        guard !businessNotifications, let identity = activeIdentity, let state = identity.snapshot,
              state.userID == pushAccount, let device = state.deviceID else { return }
        do {
            _ = try await identity.productRequest("PATCH", "v1/devices/" + device.uuidString.lowercased() + "/notification-token",
                payload: productBody(["token": "", "environment": "sandbox", "app_version": "1"]), device: true)
        } catch { record("通知停用待同步") }
    }

    private func uploadPushToken() async {
        guard businessNotifications, let pendingPushToken, let activeIdentity, let state = activeIdentity.snapshot, state.userID == pushAccount,
              let device = state.deviceID else { return }
        let token = pendingPushToken.map { String(format: "%02x", $0) }.joined()
        let entitlement = Bundle.main.object(forInfoDictionaryKey: "PersonalAgentAPNSEnvironment") as? String
        let environment = entitlement == "production" ? "production" : "sandbox"
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String ?? "1"
        do {
            _ = try await activeIdentity.productRequest("PATCH", "v1/devices/" + device.uuidString.lowercased() + "/notification-token",
                payload: productBody(["token": token, "environment": environment, "app_version": version]), device: true)
            if self.pendingPushToken == pendingPushToken && state.userID == pushAccount { self.pendingPushToken = nil }
            if !businessNotifications && state.userID == pushAccount { await removePushToken() }
        } catch {
            record("APNs token 暂未同步")
        }
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse) async {
        let info = response.notification.request.content.userInfo
        guard let conversationValue = info["conversation_id"] as? String, let conversation = UUID(uuidString: conversationValue),
              let messageValue = info["message_id"] as? String, let message = UUID(uuidString: messageValue) else { return }
        notificationTarget = MessageLocator(conversation: conversation, message: message)
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: any Error) {
        record("APNs 注册失败（\(describe(error))）")
    }
}
