import CoreLocation
import CryptoKit
import HealthKit
import Identity
import SwiftUI
import UIKit

struct RuleLeaf: Codable, Equatable {
    let id: String
    let kind: String
    let value: Int64?
    let placeRef: String?
}
struct WatchRule: Codable, Equatable {
    struct Window: Codable, Equatable { let kind: String; let timeZone: String }
    let op: String
    let window: Window
    let conditions: [RuleLeaf]
}
struct WatchDefinition: Codable, Identifiable {
    let watchKey: String
    let watchInstanceId: UUID
    let evaluationRevision: Int64
    let expiresAtMs: Int64
    let rule: WatchRule
    var id: UUID { watchInstanceId }
}
private struct ListenerSnapshot: Decodable {
    let mode: String
    let baseRevision: Int64
    let revision: Int64
    let receiptSeq: Int64
    let configDigest: String
    let upserts: [WatchDefinition]
    let removedWatchKeys: [String]
}
private struct RuleEvent: Codable, Identifiable {
    let eventId: UUID
    let watchInstanceId: UUID
    let configRevision: Int64
    let occurredAtMs: Int64
    let windowKey: String
    let data: [String: Bool]
    var id: UUID { eventId }
}
private struct EventBatchItem: Decodable {
    let id: UUID
    let status: String
    let retryable: Bool
    let code: String?
    let matchedSubscriptions: Int?
}

private enum StepReading: Equatable {
    case count(Double)
    case noVisibleData
    case failed
    case unavailable
}

struct RuleDiagnosis: Codable, Equatable {
    let evaluationRevision: Int64
    let checkedAt: Date
    var steps: Double?
    var healthStatus: String?
    var locationStatus: String?
    var eventID: UUID?
    var eventStatus: String?
    var lastEntry: Date?
}
private struct RuleReceipt: Codable {
    struct Item: Codable, Equatable { let watchInstanceId: UUID; let state: String; let reason: String? }
    let receiptSeq: Int64
    let installedRevision: Int64
    let watchResults: [Item]
}
private struct LocalRules: Codable {
    var revision: Int64 = 0
    var digest = ""
    var canonicalConfig: Data?
    var watches: [WatchDefinition] = []
    var receiptSeq: Int64 = 0
    var pendingReceipt: RuleReceipt?
    var locationDays: [String: String] = [:]
    var emitted: [String: String] = [:]
    var outbox: [RuleEvent] = []
    private var diagnosisSnapshot: [UUID: RuleDiagnosis]?
    var diagnoses: [UUID: RuleDiagnosis] {
        get { diagnosisSnapshot ?? [:] }
        set { diagnosisSnapshot = newValue }
    }
    var homeLatitude: Double?
    var homeLongitude: Double?
}

@MainActor
final class DeviceRules: NSObject, ObservableObject, @preconcurrency CLLocationManagerDelegate {
    @Published private(set) var status = ""
    @Published private(set) var watches: [WatchDefinition] = []
    @Published private(set) var diagnoses: [UUID: RuleDiagnosis] = [:]
    private let identity = IdentityStore()
    private let health = HKHealthStore()
    private let location = CLLocationManager()
    private var local = LocalRules()
    private var file: URL?
    private var user: UUID?
    private var device: UUID?
    private var observer: HKObserverQuery?
    private var locatingHome = false
    private var configuring = false
    private var receiptInFlight = false
    private var receiptDirty = false
    private var failedRegions: Set<String> = []
    private var activation: UUID?
    private var checking = false
    private var uploadInFlight = false
    private var uploadRetry: Task<Void, Never>?
    private var uploadAttempts = 0
    private var startedRegions: Set<String> = []
    private let prefix = "pa-rule-"

    override init() {
        super.init()
        location.delegate = self
    }

    func activate() async {
        guard !configuring else { return }
        configuring = true
        let attempt = UUID()
        activation = attempt
        defer { configuring = false; if activation == attempt { activation = nil } }
        do {
            guard let snapshot = try identity.cachedDeviceForLocalRules(), let registered = snapshot.deviceID else {
                deactivate()
                return
            }
            if user != snapshot.userID || device != registered {
                if user != nil { deactivate() }
                activation = attempt
                try openLocalRules(account: snapshot.userID, deviceID: registered)
                try await install()
            }
            guard activation == attempt else { return }
            await evaluate()
            do {
                try await identity.restore()
            } catch let failure as IdentityError where failure.status == 401 || failure.status == 404 {
                deactivate()
                status = "设备身份已失效，请重新登录。"
                return
            }
            guard activation == attempt else { return }
            guard identity.snapshot?.deviceID == registered else {
                deactivate()
                status = "设备身份已失效，请重新登录。"
                return
            }
            do {
                try await loadConfiguration(since: local.canonicalConfig == nil ? 0 : local.revision, attempt: attempt)
            } catch IdentityError.response where local.revision > 0 {
                try await loadConfiguration(since: 0, attempt: attempt)
            }
            guard activation == attempt else { return }
            try await install()
            try await sendReceipt()
            await evaluate()
            status = "已同步 \(watches.count) 条监听规则"
            await flushOutbox()
        } catch {
            status = "未能同步规则，已保存的事件会稍后重试。"
        }
    }

    private func openLocalRules(account: UUID, deviceID: UUID) throws {
        let target = identity.localProductDirectory(account).appendingPathComponent("rules-" + deviceID.uuidString + ".json")
        if let data = try? Data(contentsOf: target) {
            local = try JSONDecoder().decode(LocalRules.self, from: data)
        } else {
            local = LocalRules()
        }
        user = account
        device = deviceID
        file = target
        watches = local.watches
        diagnoses = local.diagnoses
    }

    private func loadConfiguration(since: Int64, attempt: UUID?) async throws {
        let requestedDevice = device
        let data = try await identity.productRequest("GET", devicePath("/listeners?since_revision=\(since)"), device: true)
        guard activation == attempt, device == requestedDevice else { return }
        let update = try productDecode(ListenerSnapshot.self, from: data)
        guard update.revision >= local.revision, update.receiptSeq >= 0, update.upserts.count <= 16,
              let wire = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let upserts = wire["upserts"] as? [[String: Any]] else { throw IdentityError.response }
        var target: [String: [String: Any]] = [:]
        switch update.mode {
        case "snapshot":
            guard update.baseRevision == 0, update.removedWatchKeys.isEmpty else { throw IdentityError.response }
        case "delta":
            guard update.baseRevision == local.revision, update.revision > local.revision,
                  let existing = local.canonicalConfig,
                  let archive = try JSONSerialization.jsonObject(with: existing) as? [[String: Any]] else { throw IdentityError.response }
            for item in archive {
                guard let key = item["watch_key"] as? String else { throw IdentityError.response }
                target[key] = item
            }
            for key in update.removedWatchKeys { target.removeValue(forKey: key) }
        default:
            throw IdentityError.response
        }
        var inputKeys = Set<String>()
        for item in upserts {
            guard let key = item["watch_key"] as? String, inputKeys.insert(key).inserted,
                  (item["schema_version"] as? Int) == 1 else { throw IdentityError.response }
            target[key] = item
        }
        guard target.count <= 16 else { throw IdentityError.response }
        let canonical = try JSONSerialization.data(withJSONObject: target.keys.sorted().compactMap { target[$0] },
                                                    options: [.sortedKeys, .withoutEscapingSlashes])
        let computed = SHA256.hash(data: canonical).map { String(format: "%02x", $0) }.joined()
        guard computed == update.configDigest else { throw IdentityError.response }
        let configurationChanged = local.canonicalConfig == nil || update.revision != local.revision
        guard configurationChanged || computed == local.digest else { throw IdentityError.response }
        var next = local
        next.receiptSeq = max(next.receiptSeq, update.receiptSeq)
        if let pending = next.pendingReceipt, pending.receiptSeq <= update.receiptSeq {
            next.pendingReceipt = nil
        }
        if configurationChanged {
            next.revision = update.revision
            next.digest = computed
            next.canonicalConfig = canonical
            next.watches = try productDecode([WatchDefinition].self, from: canonical)
            next.pendingReceipt = nil
            let incomingWatches = next.watches
            next.diagnoses = next.diagnoses.filter { id, diagnosis in
                incomingWatches.contains { $0.id == id && $0.evaluationRevision == diagnosis.evaluationRevision }
            }
            pauseRetries()
        }
        guard configurationChanged || next.receiptSeq != local.receiptSeq ||
              next.pendingReceipt?.receiptSeq != local.pendingReceipt?.receiptSeq else { return }
        try save(next)
    }

    func authorizeHealth() async {
        guard UIApplication.shared.applicationState == .active else { return }
        do {
            if HKHealthStore.isHealthDataAvailable(), let steps = HKQuantityType.quantityType(forIdentifier: .stepCount) {
                try await health.requestAuthorization(toShare: [], read: [steps])
            }
            await activate()
        } catch {
            status = "健康读取请求失败，请检查系统设置。"
        }
    }

    func authorizeLocation() {
        guard UIApplication.shared.applicationState == .active else { return }
        if location.authorizationStatus == .notDetermined { location.requestWhenInUseAuthorization() }
        else if location.authorizationStatus == .authorizedWhenInUse { location.requestAlwaysAuthorization() }
        else if location.authorizationStatus != .authorizedAlways {
            status = "请在系统设置中允许始终定位。"
            if let url = URL(string: UIApplication.openSettingsURLString) { UIApplication.shared.open(url) }
        }
    }

    var locationReady: Bool { location.authorizationStatus == .authorizedAlways }
    var homeReady: Bool { locationReady && local.homeLatitude != nil && local.homeLongitude != nil }
    var homeSetupStatus: String {
        if !locationReady { return "到家提醒需要在后台判断是否进入家附近，请允许始终定位。" }
        return homeReady ? "已设置家附近的位置。" : "到家后可以把当前位置设为家。"
    }

    func stepPreview(timeZone: String) async -> String {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: timeZone) ?? .current
        let now = Date()
        switch await countSteps(since: calendar.startOfDay(for: now), end: now) {
        case .count(let count): return "今天已读到 \(count.formatted(.number.precision(.fractionLength(0)))) 步。"
        case .noVisibleData: return "小皮暂时读不到今天的步数。可以在健康 App 中检查小皮的步数读取权限。"
        case .failed: return "暂时无法读取今天的步数，请稍后再试。"
        case .unavailable: return "此设备暂无法读取健康数据。"
        }
    }

    func checkNow() async {
        pauseRetries()
        await activate()
    }

    func pauseRetries() {
        uploadRetry?.cancel()
        uploadRetry = nil
        uploadAttempts = 0
    }

    func setHome() {
        guard user != nil, UIApplication.shared.applicationState == .active,
              location.authorizationStatus == .authorizedAlways else {
            status = "请先允许始终定位。"
            return
        }
        locatingHome = true
        location.desiredAccuracy = kCLLocationAccuracyHundredMeters
        location.requestLocation()
    }

    func deactivate() {
        activation = nil
        pauseRetries()
        locatingHome = false
        if let observer { health.stop(observer) }
        observer = nil
        for region in location.monitoredRegions where region.identifier.hasPrefix(prefix) {
            location.stopMonitoring(for: region)
        }
        startedRegions.removeAll()
        failedRegions.removeAll()
        user = nil
        device = nil
        file = nil
        local = LocalRules()
        watches = []
        diagnoses = [:]
    }

    private func devicePath(_ suffix: String) throws -> String {
        guard let device else { throw IdentityError.server(status: 401, requestID: nil) }
        return "v1/devices/" + device.uuidString.lowercased() + suffix
    }

    private func save(_ next: LocalRules) throws {
        guard let file else { throw IdentityError.response }
        try FileManager.default.createDirectory(at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
        try JSONEncoder().encode(next).write(to: file, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        local = next
        watches = next.watches
        diagnoses = next.diagnoses
    }

    private var nowMs: Int64 { Int64(Date().timeIntervalSince1970 * 1000) }

    private func install() async throws {
        let valid = watches.filter { $0.expiresAtMs > nowMs }
        let needsSteps = valid.contains { $0.rule.conditions.contains { $0.kind == "health.daily_steps" } }
        if needsSteps && fixtureSteps == nil && observer == nil, let steps = HKQuantityType.quantityType(forIdentifier: .stepCount),
           HKHealthStore.isHealthDataAvailable() {
            let query = HKObserverQuery(sampleType: steps, predicate: nil) { [weak self] _, completion, error in
                Task { @MainActor in
                    defer { completion() }
                    await self?.evaluate(observerFailed: error != nil)
                }
            }
            observer = query
            health.execute(query)
            do {
                try await health.enableBackgroundDelivery(for: steps, frequency: .hourly)
            } catch {
                health.stop(query)
                observer = nil
            }
        } else if !needsSteps, let observer {
            health.stop(observer)
            self.observer = nil
        }
        let geofences = valid.filter { $0.rule.conditions.contains { $0.kind == "location.entered" } }
        let allowed = Set(geofences.map { prefix + $0.id.uuidString })
        for region in location.monitoredRegions where region.identifier.hasPrefix(prefix) && !allowed.contains(region.identifier) {
            location.stopMonitoring(for: region)
            startedRegions.remove(region.identifier)
        }
        if location.authorizationStatus == .authorizedAlways, let latitude = local.homeLatitude,
           let longitude = local.homeLongitude, CLLocationManager.isMonitoringAvailable(for: CLCircularRegion.self) {
            let center = CLLocationCoordinate2D(latitude: latitude, longitude: longitude)
            let installed = Set(location.monitoredRegions.map { $0.identifier })
            startedRegions.formUnion(installed.intersection(allowed))
            for watch in geofences {
                let key = prefix + watch.id.uuidString
                if !installed.contains(key) {
                    let region = CLCircularRegion(center: center, radius: min(200, max(1, location.maximumRegionMonitoringDistance)),
                                                  identifier: key)
                    region.notifyOnExit = false
                    location.startMonitoring(for: region)
                }
            }
        }
    }

    private func watchResults() -> [RuleReceipt.Item] {
        watches.map { watch in
            let supportsHealth = !watch.rule.conditions.contains { $0.kind == "health.daily_steps" } || observer != nil || fixtureSteps != nil
            let supportsLocation = !watch.rule.conditions.contains { $0.kind == "location.entered" } ||
                (location.authorizationStatus == .authorizedAlways && startedRegions.contains(prefix + watch.id.uuidString))
            let running = supportsHealth && supportsLocation && watch.expiresAtMs > nowMs
            let failed = failedRegions.contains(prefix + watch.id.uuidString)
            return RuleReceipt.Item(watchInstanceId: watch.id, state: running ? "running" : (failed ? "failed" : "blocked"),
                                    reason: running ? nil : "check_local_permission_or_configuration")
        }
    }

    func installationStatus(for watch: WatchDefinition) -> String {
        switch watchResults().first(where: { $0.watchInstanceId == watch.id })?.state {
        case "running": "规则已安装"
        case "failed": "监听安装失败"
        default: "规则已同步，监听尚未就绪"
        }
    }

    private func sendReceipt() async throws {
        guard local.revision > 0, let currentDevice = device else { return }
        if receiptInFlight { receiptDirty = true; return }
        receiptInFlight = true
        var synchronized = false
        defer {
            receiptInFlight = false
            if receiptDirty {
                receiptDirty = false
                Task { try? await sendReceipt() }
            } else if synchronized && !configuring {
                Task { await flushOutbox() }
            }
        }
        var revision = local.revision
        var recoveredConflict = false
        let encoder = JSONEncoder()
        encoder.keyEncodingStrategy = .convertToSnakeCase
        repeat {
            receiptDirty = false
            var next = local
            let request: RuleReceipt
            if let pending = next.pendingReceipt {
                request = pending
            } else {
                guard next.receiptSeq < Int64.max else { throw IdentityError.response }
                next.receiptSeq += 1
                request = RuleReceipt(receiptSeq: next.receiptSeq, installedRevision: revision, watchResults: watchResults())
                next.pendingReceipt = request
                try save(next)
            }
            do {
                _ = try await identity.productRequest("POST", devicePath("/listeners/receipts"), payload: encoder.encode(request), device: true)
            } catch let failure as IdentityError where failure.status == 409 && !recoveredConflict {
                recoveredConflict = true
                try await loadConfiguration(since: 0, attempt: activation)
                guard device == currentDevice else { return }
                try await install()
                revision = local.revision
                receiptDirty = true
                continue
            }
            guard device == currentDevice, local.revision == revision, local.pendingReceipt?.receiptSeq == request.receiptSeq else { return }
            next = local
            next.pendingReceipt = nil
            try save(next)
            // Replaying a persisted receipt does not acknowledge the current local state.
            receiptDirty = request.watchResults != watchResults()
        } while receiptDirty
        synchronized = true
    }

    private func localCalendar(_ watch: WatchDefinition) -> Calendar? {
        guard let zone = TimeZone(identifier: watch.rule.window.timeZone) else { return nil }
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = zone
        return calendar
    }

    private func day(_ date: Date, calendar: Calendar) -> String {
        let pieces = calendar.dateComponents([.year, .month, .day], from: date)
        return String(format: "%04d-%02d-%02d", pieces.year ?? 0, pieces.month ?? 0, pieces.day ?? 0)
    }

    private var fixtureSteps: StepReading? {
        #if UI_TESTING
        if let value = ProcessInfo.processInfo.environment["PERSONAL_AGENT_UI_HEALTH"] {
            switch value {
            case "empty": return .noVisibleData
            case "failed": return .failed
            default: if let count = Double(value), count.isFinite, count >= 0 { return .count(count) }
            }
        }
        #endif
        return nil
    }

    private func countSteps(since start: Date, end: Date) async -> StepReading {
        if let fixtureSteps { return fixtureSteps }
        guard HKHealthStore.isHealthDataAvailable(),
              let steps = HKQuantityType.quantityType(forIdentifier: .stepCount) else { return .unavailable }
        let range = HKQuery.predicateForSamples(withStart: start, end: end)
        let descriptor = HKStatisticsQueryDescriptor(predicate: .quantitySample(type: steps, predicate: range),
                                                     options: .cumulativeSum)
        do {
            let result = try await descriptor.result(for: health)
            guard let count = result?.sumQuantity()?.doubleValue(for: .count()) else { return .noVisibleData }
            return count.isFinite && count >= 0 ? .count(count) : .failed
        } catch {
            return .failed
        }
    }

    private func evaluate(observerFailed: Bool = false) async {
        guard !checking, let owner = user, let currentDevice = device else { return }
        checking = true
        defer { checking = false }
        let now = Date()
        let observedAt = Int64(now.timeIntervalSince1970 * 1000)
        let revision = local.revision
        let active = watches.filter { $0.expiresAtMs > observedAt }
        var ready: [(WatchDefinition, String)] = []
        var cachedCounts: [Date: StepReading] = [:]
        var checked: [UUID: RuleDiagnosis] = [:]
        for watch in active {
            guard let calendar = localCalendar(watch) else { continue }
            let today = day(now, calendar: calendar)
            let key = watch.id.uuidString + ":" + String(watch.evaluationRevision)
            let last = local.diagnoses[watch.id]
            var result = RuleDiagnosis(evaluationRevision: watch.evaluationRevision, checkedAt: now)
            result.lastEntry = last?.lastEntry
            var met = true
            for leaf in watch.rule.conditions {
                if leaf.kind == "location.entered" {
                    let region = prefix + watch.id.uuidString
                    if location.authorizationStatus != .authorizedAlways { result.locationStatus = "需要始终允许定位" }
                    else if failedRegions.contains(region) { result.locationStatus = "围栏注册失败" }
                    else if startedRegions.contains(region) { result.locationStatus = "围栏已注册" }
                    else { result.locationStatus = "等待围栏注册" }
                    if location.authorizationStatus != .authorizedAlways || local.locationDays[watch.id.uuidString] != today { met = false }
                } else if leaf.kind == "health.daily_steps" {
                    let start = calendar.startOfDay(for: now)
                    let reading: StepReading
                    if observerFailed { reading = .failed }
                    else if let cached = cachedCounts[start] { reading = cached }
                    else {
                        reading = await countSteps(since: start, end: now)
                        cachedCounts[start] = reading
                    }
                    switch reading {
                    case .count(let count):
                        result.steps = count
                        if let threshold = leaf.value, count >= Double(threshold) {
                            result.healthStatus = "已达到目标"
                        } else {
                            result.healthStatus = "尚未达到目标"
                            met = false
                        }
                    case .noVisibleData: result.healthStatus = "暂无可读步数"; met = false
                    case .failed: result.healthStatus = "步数读取失败"; met = false
                    case .unavailable: result.healthStatus = "此设备暂无法读取健康数据"; met = false
                    }
                } else { met = false }
            }
            checked[watch.id] = result
            if met && local.emitted[key] != today { ready.append((watch, today)) }
        }
        guard user == owner, device == currentDevice, local.revision == revision else { return }
        do {
            var next = local
            for (id, var remote) in checked {
                remote.eventID = next.diagnoses[id]?.eventID
                remote.eventStatus = next.diagnoses[id]?.eventStatus
                remote.lastEntry = next.diagnoses[id]?.lastEntry
                next.diagnoses[id] = remote
            }
            next.outbox.removeAll { nowMs - $0.occurredAtMs > 86_400_000 }
            for (watch, today) in ready {
                guard next.outbox.count < 128 else { break }
                let key = watch.id.uuidString + ":" + String(watch.evaluationRevision)
                if next.emitted[key] == today { continue }
                next.emitted[key] = today
                let eventID = UUID()
                next.outbox.append(RuleEvent(eventId: eventID, watchInstanceId: watch.id, configRevision: revision,
                                            occurredAtMs: observedAt, windowKey: today, data: ["matched": true]))
                next.diagnoses[watch.id]?.eventID = eventID
                next.diagnoses[watch.id]?.eventStatus = "已命中，待上传"
            }
            try save(next)
            if !configuring { Task { await self.flushOutbox() } }
        } catch { status = "设备事件暂未保存，请重新同步。" }
    }

    private func flushOutbox() async {
        guard !uploadInFlight, !receiptInFlight, let activeDevice = device, !local.outbox.isEmpty else { return }
        uploadInFlight = true
        defer { uploadInFlight = false }
        let revision = local.revision
        // Drain only entries present at the start. The next synchronization retries unconfirmed entries.
        var remaining = Set(local.outbox.map(\.id))
        let encoder = JSONEncoder()
        encoder.keyEncodingStrategy = .convertToSnakeCase
        do {
            for _ in 0..<4 { // The persisted outbox holds at most 128 entries.
                guard !remaining.isEmpty, device == activeDevice, local.revision == revision, !receiptInFlight else { return }
                if local.pendingReceipt != nil { try await sendReceipt() }
                guard device == activeDevice, local.revision == revision,
                      !receiptInFlight, local.pendingReceipt == nil else { return }

                let unavailable = Set(watchResults().filter { $0.state != "running" }.map(\.watchInstanceId))
                let sending = Array(local.outbox.lazy.filter {
                    remaining.contains($0.id) && !unavailable.contains($0.watchInstanceId)
                }.prefix(32))
                guard !sending.isEmpty else { return }
                let requested = Set(sending.map(\.id))
                remaining.subtract(requested)
                let data = try await identity.productRequest("POST", devicePath("/events"), payload: encoder.encode(sending), device: true)
                let reply = try productDecode([EventBatchItem].self, from: data)
                guard device == activeDevice, local.revision == revision else { return }

                let acknowledged = Set(reply.filter {
                    requested.contains($0.id) && ($0.status == "accepted" || $0.status == "duplicate" || ($0.status == "rejected" && !$0.retryable))
                }.map(\.id))
                var next = local
                for item in reply where requested.contains(item.id) {
                    guard let event = sending.first(where: { $0.id == item.id }),
                          next.diagnoses[event.watchInstanceId]?.eventID == item.id else { continue }
                    switch item.status {
                    case "accepted", "duplicate":
                        next.diagnoses[event.watchInstanceId]?.eventStatus =
                            item.matchedSubscriptions == 0 ? "服务已接收，暂无有效任务" : "服务已接收，等待任务结果"
                    case "rejected" where !item.retryable:
                        next.diagnoses[event.watchInstanceId]?.eventStatus = "事件已失效，请重新检查规则"
                    default:
                        next.diagnoses[event.watchInstanceId]?.eventStatus = "等待重新上传"
                    }
                }
                next.outbox.removeAll { acknowledged.contains($0.id) }
                try save(next)
                if !requested.isSubset(of: acknowledged) { scheduleUploadRetry() }
                if reply.contains(where: { requested.contains($0.id) && $0.status == "rejected" && !$0.retryable }) {
                    status = "部分事件已过期或不再符合当前配置。"
                }
            }
            if local.outbox.isEmpty { pauseRetries() }
        } catch let error as IdentityError {
            if case .server(let code, _) = error, code < 500 && code != 429 {
                status = "事件上传被拒绝，请重新同步规则。"
                return
            }
            scheduleUploadRetry()
            status = "事件已保存，等待重新上传。"
        } catch {
            status = "事件已保存，等待网络恢复后再上传。"
            scheduleUploadRetry()
        }
    }

    private func scheduleUploadRetry() {
        guard uploadRetry == nil, uploadAttempts < 2, UIApplication.shared.applicationState == .active else { return }
        uploadAttempts += 1
        let delay = uploadAttempts == 1 ? 2 : 8
        uploadRetry = Task { [weak self] in
            do { try await Task.sleep(for: .seconds(delay)) } catch { return }
            guard let self else { return }
            self.uploadRetry = nil
            guard UIApplication.shared.applicationState == .active else { return }
            await self.flushOutbox()
        }
    }

    func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
        objectWillChange.send()
        if manager.authorizationStatus != .authorizedAlways {
            for region in manager.monitoredRegions where region.identifier.hasPrefix(prefix) {
                manager.stopMonitoring(for: region)
            }
            startedRegions.removeAll()
        }
        if user != nil { Task { await activate() } }
    }

    func locationManager(_ manager: CLLocationManager, didUpdateLocations locations: [CLLocation]) {
        guard locatingHome else { return }
        locatingHome = false
        guard let coordinate = locations.last?.coordinate, manager.authorizationStatus == .authorizedAlways else { return }
        do {
            var next = local
            next.homeLatitude = coordinate.latitude
            next.homeLongitude = coordinate.longitude
            next.locationDays.removeAll()
            for region in manager.monitoredRegions where region.identifier.hasPrefix(prefix) { manager.stopMonitoring(for: region) }
            startedRegions.removeAll()
            try save(next)
            objectWillChange.send()
            Task { await activate() }
        } catch { status = "未能保存家附近的围栏。" }
    }

    func locationManager(_ manager: CLLocationManager, didFailWithError error: Error) {
        locatingHome = false
        status = "无法取得当前位置。"
    }

    func locationManager(_ manager: CLLocationManager, didStartMonitoringFor region: CLRegion) {
        guard region.identifier.hasPrefix(prefix) else { return }
        startedRegions.insert(region.identifier)
        failedRegions.remove(region.identifier)
        Task { try? await sendReceipt() }
    }

    func locationManager(_ manager: CLLocationManager, monitoringDidFailFor region: CLRegion?, withError error: Error) {
        guard let region, region.identifier.hasPrefix(prefix) else { return }
        startedRegions.remove(region.identifier)
        failedRegions.insert(region.identifier)
        status = "围栏登记失败，请检查定位权限。"
        Task { try? await sendReceipt() }
    }

    func locationManager(_ manager: CLLocationManager, didEnterRegion region: CLRegion) {
        guard region.identifier.hasPrefix(prefix), manager.authorizationStatus == .authorizedAlways else { return }
        if user == nil, let cached = try? identity.cachedDeviceForLocalRules(), let registered = cached.deviceID {
            try? openLocalRules(account: cached.userID, deviceID: registered)
        }
        guard
              let uuid = UUID(uuidString: String(region.identifier.dropFirst(prefix.count))),
              let watch = watches.first(where: { $0.id == uuid && $0.expiresAtMs > nowMs }),
              let calendar = localCalendar(watch) else { return }
        do {
            var next = local
            let now = Date()
            next.locationDays[uuid.uuidString] = day(now, calendar: calendar)
            if next.diagnoses[uuid] == nil {
                next.diagnoses[uuid] = RuleDiagnosis(evaluationRevision: watch.evaluationRevision, checkedAt: now)
            }
            next.diagnoses[uuid]?.lastEntry = now
            try save(next)
            Task { await evaluate() }
        } catch { status = "未能保存本次围栏事件。" }
    }
}

struct DeviceRulePanel: View {
    @ObservedObject var deviceRules: DeviceRules
    var body: some View {
        Form {
            Section {
                Button("允许读取步数") { Task { await deviceRules.authorizeHealth() } }
                Button("设置定位权限") { deviceRules.authorizeLocation() }
                Button("将当前位置设为家") { deviceRules.setHome() }
                Button("立即检查") { Task { await deviceRules.checkNow() } }
                    .accessibilityIdentifier("device-rules.check")
            }
            if !deviceRules.status.isEmpty { Text(deviceRules.status).foregroundStyle(.secondary) }
            ForEach(deviceRules.watches) { watch in
                Section {
                    RuleDiagnosisRows(watch: watch, deviceRules: deviceRules)
                } header: {
                    Text(watch.rule.conditions.map { $0.kind == "health.daily_steps" ? "当天步数" : "进入家附近" }.joined(separator: " 且 "))
                }
            }
        }
        .navigationTitle("设备监听")
        .task { await deviceRules.activate() }
    }
}

struct RuleDiagnosisRows: View {
    let watch: WatchDefinition
    @ObservedObject var deviceRules: DeviceRules

    var body: some View {
        Text(deviceRules.installationStatus(for: watch))
        if let diagnosis = deviceRules.diagnoses[watch.id] {
            LabeledContent("最近检查", value: diagnosis.checkedAt.formatted(date: .omitted, time: .shortened))
            if let status = diagnosis.healthStatus {
                if let steps = diagnosis.steps, let goal = watch.rule.conditions.first(where: { $0.kind == "health.daily_steps" })?.value {
                    LabeledContent("今天步数", value: "\(steps.formatted(.number.precision(.fractionLength(0)))) / \(goal.formatted()) 步")
                }
                Text(status).accessibilityIdentifier("device-rules.health-result")
            }
            if let status = diagnosis.locationStatus { Text(status) }
            if let date = diagnosis.lastEntry {
                LabeledContent("最近进入围栏", value: date.formatted(date: .abbreviated, time: .shortened))
            }
            if let status = diagnosis.eventStatus { Text(status).accessibilityIdentifier("device-rules.report-result") }
        }
    }
}
