import CoreLocation
import CryptoKit
import HealthKit
import Identity
import SwiftUI
import UIKit

enum ReminderPlace: String {
    case home, work
    var title: String { self == .home ? "家" : "公司" }
}

struct RuleLeaf: Codable, Equatable {
    let id: String
    let kind: String
    let value: Int64?
    let placeRef: String?
    let activity: String?

    var place: ReminderPlace? { placeRef.flatMap(ReminderPlace.init(rawValue:)) }
}
struct WatchRule: Codable, Equatable {
    struct Window: Codable, Equatable { let kind: String; let timeZone: String }
    let op: String
    let window: Window
    let conditions: [RuleLeaf]
    var place: ReminderPlace? { conditions.first { $0.place != nil }?.place }
    var isDeparture: Bool { conditions.first?.kind == "location.exited" }
}
struct WatchDefinition: Codable, Identifiable {
    let watchKey: String
    let watchInstanceId: UUID
    let evaluationRevision: Int64
    let expiresAtMs: Int64
    let effectiveFromMs: Int64?
    let rule: WatchRule
    var id: UUID { watchInstanceId }
}
private enum HealthSignal: String, CaseIterable {
    case steps = "health.daily_steps"
    case workout = "health.workout.completed"
    case sleep = "health.sleep.completed"

    var sampleType: HKSampleType? {
        switch self {
        case .steps: HKQuantityType.quantityType(forIdentifier: .stepCount)
        case .workout: HKObjectType.workoutType()
        case .sleep: HKCategoryType.categoryType(forIdentifier: .sleepAnalysis)
        }
    }
}

private struct WorkoutCompletion: Sendable {
    let sample: UUID
    let activity: UInt
    let end: Date
}

private struct SleepSample: Sendable {
    let value: Int
    let start: Date
    let end: Date
}

private struct MatchedWindow {
    let key: String
    let end: Date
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
    var lastExit: Date?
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
    var workLatitude: Double?
    var workLongitude: Double?
}

@MainActor
final class DeviceRules: NSObject, ObservableObject, @preconcurrency CLLocationManagerDelegate {
    @Published private(set) var status = ""
    @Published private(set) var watches: [WatchDefinition] = []
    @Published private(set) var diagnoses: [UUID: RuleDiagnosis] = [:]
    private let identity: IdentityStore
    private let health = HKHealthStore()
    private let location = CLLocationManager()
    private var local = LocalRules()
    private var file: URL?
    private var user: UUID?
    private var device: UUID?
    private var observers: [HealthSignal: HKObserverQuery] = [:]
    private var locatingPlace: ReminderPlace?
    private var configuring = false
    private var activationRequested = false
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

    init(identity: IdentityStore) {
        self.identity = identity
        super.init()
        location.delegate = self
    }

    func activate() async {
        // A task edit or permission change can arrive after the current listener snapshot.
        if configuring { activationRequested = true; return }
        configuring = true
        defer { configuring = false }
        repeat {
            activationRequested = false
            await synchronizeRules()
        } while activationRequested
    }

    private func synchronizeRules() async {
        let attempt = UUID()
        activation = attempt
        defer { if activation == attempt { activation = nil } }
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
            guard activation == attempt else { return }
            do {
                try await loadConfiguration(since: local.canonicalConfig == nil ? 0 : local.revision, attempt: attempt)
            } catch IdentityError.response where local.revision > 0 {
                try await loadConfiguration(since: 0, attempt: attempt)
            }
            guard activation == attempt else { return }
            try await install()
            guard activation == attempt else { return }
            try await sendReceipt()
            guard activation == attempt else { return }
            await evaluate()
            guard activation == attempt else { return }
            status = "已同步 \(watches.count) 条监听规则"
            await flushOutbox()
        } catch let failure as IdentityError where failure.status == 401 || failure.status == 404 {
            guard activation == attempt else { return }
            deactivate()
            status = "设备身份已失效，请重新登录。"
        } catch {
            guard activation == attempt else { return }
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

    func authorizeHealth(kind: String = "health.daily_steps") async {
        guard UIApplication.shared.applicationState == .active, let signal = HealthSignal(rawValue: kind) else { return }
        do {
            if !hasHealthFixture(signal) {
                guard HKHealthStore.isHealthDataAvailable(), let type = signal.sampleType else {
                    status = "此设备暂无法读取健康数据。"
                    return
                }
                try await health.requestAuthorization(toShare: [], read: [type])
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

    var locationReady: Bool {
        #if UI_TESTING
        if departureFixture { return true }
        #endif
        return location.authorizationStatus == .authorizedAlways
    }

    private func center(for place: ReminderPlace) -> CLLocationCoordinate2D? {
        #if UI_TESTING
        if departureFixture && place == .work { return CLLocationCoordinate2D(latitude: 0, longitude: 0) }
        #endif
        guard let latitude = place == .home ? local.homeLatitude : local.workLatitude,
              let longitude = place == .home ? local.homeLongitude : local.workLongitude else { return nil }
        return CLLocationCoordinate2D(latitude: latitude, longitude: longitude)
    }

    func hasLocation(for place: ReminderPlace) -> Bool {
        locationReady && center(for: place) != nil
    }

    func setupStatus(for place: ReminderPlace) -> String {
        if !locationReady { return "地点提醒需要在后台判断是否进出区域，请允许始终定位。" }
        return hasLocation(for: place) ? "已设置\(place.title)附近的位置。更改会影响此地点的所有提醒。"
            : "到\(place.title)后，将当前位置设为\(place.title)。位置仅保存在这台 iPhone 上。"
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

    func setPlace(_ place: ReminderPlace) {
        guard locatingPlace == nil else { return }
        guard user != nil, UIApplication.shared.applicationState == .active,
              location.authorizationStatus == .authorizedAlways else {
            status = "请先允许始终定位。"
            return
        }
        locatingPlace = place
        location.desiredAccuracy = kCLLocationAccuracyHundredMeters
        location.requestLocation()
    }

    func deactivate() {
        activation = nil
        activationRequested = false
        pauseRetries()
        locatingPlace = nil
        for observer in observers.values { health.stop(observer) }
        observers.removeAll()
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

    private func regionKey(_ watch: WatchDefinition) -> String {
        prefix + watch.id.uuidString + (watch.rule.isDeparture ? "-\(watch.evaluationRevision)" : "")
    }

    private func install() async throws {
        guard let currentDevice = device else { return }
        let valid = watches.filter { $0.expiresAtMs > nowMs }
        let signals = Set(valid.flatMap { $0.rule.conditions.compactMap { HealthSignal(rawValue: $0.kind) } })
        for signal in HealthSignal.allCases {
            guard let type = signal.sampleType else { continue }
            guard signals.contains(signal), !hasHealthFixture(signal), HKHealthStore.isHealthDataAvailable() else {
                if let observer = observers.removeValue(forKey: signal) {
                    health.stop(observer)
                    _ = try? await health.disableBackgroundDelivery(for: type)
                    guard device == currentDevice else { return }
                }
                continue
            }
            if observers[signal] == nil {
                let query = HKObserverQuery(sampleType: type, predicate: nil) { [weak self] _, completion, failure in
                    Task { @MainActor in
                        defer { completion() }
                        if failure == nil { await self?.evaluate() }
                    }
                }
                observers[signal] = query
                health.execute(query)
                // Foreground reads and queries remain available if background registration fails.
                _ = try? await health.enableBackgroundDelivery(for: type, frequency: signal == .steps ? .hourly : .immediate)
                guard device == currentDevice else { return }
            }
        }
        let geofences = valid.filter { $0.rule.place != nil }
        let allowed = Set(geofences.map(regionKey))
        for region in location.monitoredRegions where region.identifier.hasPrefix(prefix) && !allowed.contains(region.identifier) {
            location.stopMonitoring(for: region)
            startedRegions.remove(region.identifier)
        }
        startedRegions.formIntersection(allowed)
        failedRegions.formIntersection(allowed)
        guard locationReady else { return }
        for watch in geofences {
            guard let place = watch.rule.place, let center = center(for: place) else { continue }
            let key = regionKey(watch)
            #if UI_TESTING
            if departureFixture && watch.rule.isDeparture {
                startedRegions.insert(key)
                continue
            }
            #endif
            guard CLLocationManager.isMonitoringAvailable(for: CLCircularRegion.self) else { continue }
            if let existing = location.monitoredRegions.first(where: { $0.identifier == key }) as? CLCircularRegion,
               existing.center.latitude == center.latitude, existing.center.longitude == center.longitude {
                startedRegions.insert(key)
                continue
            }
            let region = CLCircularRegion(center: center, radius: min(200, max(1, location.maximumRegionMonitoringDistance)),
                                         identifier: key)
            region.notifyOnEntry = !watch.rule.isDeparture
            region.notifyOnExit = watch.rule.isDeparture
            location.startMonitoring(for: region)
        }
    }

    private func watchResults() -> [RuleReceipt.Item] {
        watches.map { watch in
            let healthSignals = watch.rule.conditions.compactMap { HealthSignal(rawValue: $0.kind) }
            let supportsHealth = healthSignals.allSatisfy { observers[$0] != nil || hasHealthFixture($0) }
            let supportsLocation = watch.rule.place.map { hasLocation(for: $0) && startedRegions.contains(regionKey(watch)) } ?? true
            let running = supportsHealth && supportsLocation && watch.expiresAtMs > nowMs
            let failed = failedRegions.contains(regionKey(watch))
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

    private func hasHealthFixture(_ signal: HealthSignal) -> Bool {
        if signal == .steps { return fixtureSteps != nil }
        #if UI_TESTING
        return ProcessInfo.processInfo.environment["PERSONAL_AGENT_UI_COMPLETION"] != nil
        #else
        return false
        #endif
    }

    private func completedWorkouts(now: Date) async -> [WorkoutCompletion]? {
        #if UI_TESTING
        if let fixture = ProcessInfo.processInfo.environment["PERSONAL_AGENT_UI_COMPLETION"] {
            guard fixture == "workout" else { return [] }
            return [WorkoutCompletion(sample: UUID(uuid: (156, 210, 50, 21, 91, 211, 77, 56, 178, 56, 70, 94, 214, 24, 73, 189)),
                                      activity: HKWorkoutActivityType.running.rawValue, end: now)]
        }
        #endif
        guard HKHealthStore.isHealthDataAvailable() else { return nil }
        let predicate = HKQuery.predicateForSamples(withStart: now.addingTimeInterval(-86_400), end: now, options: .strictEndDate)
        return await withCheckedContinuation { continuation in
            let query = HKSampleQuery(sampleType: HKObjectType.workoutType(), predicate: predicate, limit: 64,
                                      sortDescriptors: [NSSortDescriptor(key: HKSampleSortIdentifierEndDate, ascending: false)]) { _, samples, error in
                guard error == nil else { continuation.resume(returning: nil); return }
                let values = (samples as? [HKWorkout] ?? []).map {
                    WorkoutCompletion(sample: $0.uuid, activity: $0.workoutActivityType.rawValue, end: $0.endDate)
                }
                continuation.resume(returning: values)
            }
            health.execute(query)
        }
    }

    private func sleepSamples(now: Date) async -> [SleepSample]? {
        #if UI_TESTING
        if let fixture = ProcessInfo.processInfo.environment["PERSONAL_AGENT_UI_COMPLETION"] {
            guard fixture == "sleep" else { return [] }
            let start = now.addingTimeInterval(-7 * 3600)
            return [SleepSample(value: HKCategoryValueSleepAnalysis.asleepCore.rawValue, start: start, end: now),
                    SleepSample(value: HKCategoryValueSleepAnalysis.inBed.rawValue, start: start, end: now)]
        }
        #endif
        guard HKHealthStore.isHealthDataAvailable(), let type = HealthSignal.sleep.sampleType else { return nil }
        let predicate = HKQuery.predicateForSamples(withStart: now.addingTimeInterval(-36 * 3600), end: now, options: .strictEndDate)
        return await withCheckedContinuation { continuation in
            let query = HKSampleQuery(sampleType: type, predicate: predicate, limit: 256,
                                      sortDescriptors: [NSSortDescriptor(key: HKSampleSortIdentifierEndDate, ascending: false)]) { _, samples, error in
                guard error == nil else { continuation.resume(returning: nil); return }
                let values = (samples as? [HKCategorySample] ?? []).map {
                    SleepSample(value: $0.value, start: $0.startDate, end: $0.endDate)
                }
                continuation.resume(returning: values)
            }
            health.execute(query)
        }
    }

    private func workoutMatches(_ activity: UInt, _ filter: String?) -> Bool {
        switch filter {
        case "any": true
        case "running": activity == HKWorkoutActivityType.running.rawValue
        case "walking": activity == HKWorkoutActivityType.walking.rawValue
        case "cycling": activity == HKWorkoutActivityType.cycling.rawValue
        default: false
        }
    }

    private func completionKey(watch: UUID, sample: UUID) -> String {
        var digest = Array(SHA256.hash(data: Data((watch.uuidString + ":" + sample.uuidString).utf8)).prefix(16))
        digest[6] = (digest[6] & 0x0f) | 0x80
        digest[8] = (digest[8] & 0x3f) | 0x80
        return UUID(uuid: (digest[0], digest[1], digest[2], digest[3], digest[4], digest[5], digest[6], digest[7],
                           digest[8], digest[9], digest[10], digest[11], digest[12], digest[13], digest[14], digest[15]))
            .uuidString.lowercased()
    }

    private func completedSleepEnds(_ samples: [SleepSample]) -> [Date] {
        let stages = samples.filter {
            guard let stage = HKCategoryValueSleepAnalysis(rawValue: $0.value) else { return false }
            switch stage {
            case .asleepUnspecified, .asleepCore, .asleepDeep, .asleepREM: return $0.end > $0.start
            default: return false
            }
        }.sorted { $0.start < $1.start }
        struct Session {
            var start: Date
            var end: Date
            var duration: TimeInterval
        }
        var sessions: [Session] = []
        for stage in stages {
            if var last = sessions.last, stage.start.timeIntervalSince(last.end) <= 3600 {
                if stage.end > last.end {
                    last.duration += stage.end.timeIntervalSince(max(last.end, stage.start))
                    last.end = stage.end
                    sessions[sessions.count - 1] = last
                }
            } else {
                sessions.append(Session(start: stage.start, end: stage.end, duration: stage.end.timeIntervalSince(stage.start)))
            }
        }
        return sessions.compactMap { session in
            guard session.duration >= 4 * 3600 else { return nil }
            let maxEnd = session.end.addingTimeInterval(3600)
            let bedEnd = samples.filter {
                $0.value == HKCategoryValueSleepAnalysis.inBed.rawValue && $0.start <= session.start &&
                    $0.end >= session.end && $0.end <= maxEnd
            }.map(\.end).max()
            let wake = samples.filter {
                $0.value == HKCategoryValueSleepAnalysis.awake.rawValue && $0.start >= session.end &&
                    $0.start <= maxEnd && $0.end.timeIntervalSince($0.start) >= 10 * 60
            }.map(\.start).min()
            return bedEnd ?? wake
        }
    }

    private func evaluate() async {
        guard !checking, let owner = user, let currentDevice = device else { return }
        checking = true
        defer { checking = false }
        let now = Date()
        let observedAt = Int64(now.timeIntervalSince1970 * 1000)
        let revision = local.revision
        let active = watches.filter { $0.expiresAtMs > observedAt }
        var ready: [(WatchDefinition, MatchedWindow)] = []
        let signals = Set(active.flatMap { $0.rule.conditions.map(\.kind) })
        let workout = signals.contains(HealthSignal.workout.rawValue) ? await completedWorkouts(now: now) : nil
        let sleep = signals.contains(HealthSignal.sleep.rawValue) ? await sleepSamples(now: now) : nil
        var cachedCounts: [Date: StepReading] = [:]
        var checked: [UUID: RuleDiagnosis] = [:]
        for watch in active {
            guard let calendar = localCalendar(watch) else { continue }
            let today = day(now, calendar: calendar)
            let key = watch.id.uuidString + ":" + String(watch.evaluationRevision)
            var result = RuleDiagnosis(evaluationRevision: watch.evaluationRevision, checkedAt: now)
            var met = true
            if let place = watch.rule.place {
                let region = regionKey(watch)
                if !hasLocation(for: place) { result.locationStatus = setupStatus(for: place) }
                else if failedRegions.contains(region) { result.locationStatus = "围栏注册失败" }
                else if startedRegions.contains(region) { result.locationStatus = "围栏已注册" }
                else { result.locationStatus = "等待围栏注册" }
                if watch.rule.isDeparture {
                    // Only a didExitRegion callback can create a departure, never a state refresh.
                    checked[watch.id] = result
                    continue
                }
            }
            if let cutoff = watch.effectiveFromMs, let leaf = watch.rule.conditions.first {
                let after = Date(timeIntervalSince1970: Double(cutoff) / 1000)
                var matches: [MatchedWindow] = []
                if leaf.kind == HealthSignal.workout.rawValue {
                    if let workout {
                        matches = workout.filter { $0.end >= after && workoutMatches($0.activity, leaf.activity) }
                            .map { MatchedWindow(key: completionKey(watch: watch.id, sample: $0.sample), end: $0.end) }
                    }
                    result.healthStatus = workout == nil ? "训练读取失败" : (matches.isEmpty ? "等待可读的训练完成记录" : "已读取训练完成记录")
                } else if leaf.kind == HealthSignal.sleep.rawValue {
                    if let sleep {
                        matches = completedSleepEnds(sleep).filter { $0 >= after && $0 <= now }
                            .map { MatchedWindow(key: day($0, calendar: calendar), end: $0) }
                    }
                    result.healthStatus = sleep == nil ? "睡眠读取失败" : (matches.isEmpty ? "等待可读的主睡眠完成记录" : "已读取主睡眠完成记录")
                }
                checked[watch.id] = result
                let fresh = matches.filter { now.timeIntervalSince($0.end) <= 86_400 }
                ready.append(contentsOf: fresh.map { (watch, $0) })
                continue
            }
            for leaf in watch.rule.conditions {
                if leaf.kind == "location.entered" {
                    if !hasLocation(for: .home) || local.locationDays[watch.id.uuidString] != today { met = false }
                } else if leaf.kind == "health.daily_steps" {
                    let start = calendar.startOfDay(for: now)
                    let reading: StepReading
                    if let cached = cachedCounts[start] { reading = cached }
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
            if met && local.emitted[key] != today { ready.append((watch, MatchedWindow(key: today, end: now))) }
        }
        guard user == owner, device == currentDevice, local.revision == revision else { return }
        do {
            var next = local
            for (id, var remote) in checked {
                remote.eventID = next.diagnoses[id]?.eventID
                remote.eventStatus = next.diagnoses[id]?.eventStatus
                remote.lastEntry = next.diagnoses[id]?.lastEntry
                remote.lastExit = next.diagnoses[id]?.lastExit
                next.diagnoses[id] = remote
            }
            next.outbox.removeAll { nowMs - $0.occurredAtMs > 86_400_000 }
            let currentKeys = Set(active.map { $0.id.uuidString + ":" + String($0.evaluationRevision) })
            next.emitted = next.emitted.filter { key, value in
                if let separator = key.firstIndex(of: "#"), let at = Int64(value) {
                    return currentKeys.contains(String(key[..<separator])) && observedAt - at <= 86_400_000
                }
                return currentKeys.contains(key)
            }
            for (watch, match) in ready {
                guard next.outbox.count < 128 else { break }
                let scope = watch.id.uuidString + ":" + String(watch.evaluationRevision)
                let at = match.end.timeIntervalSince1970.milliseconds
                let completion = watch.effectiveFromMs != nil
                let key = completion ? scope + "#" + match.key : scope
                let value = completion ? String(at) : match.key
                if completion ? next.emitted[key] != nil : next.emitted[key] == value { continue }
                next.emitted[key] = value
                let eventID = UUID()
                next.outbox.append(RuleEvent(eventId: eventID, watchInstanceId: watch.id, configRevision: revision,
                                            occurredAtMs: at, windowKey: match.key, data: ["matched": true]))
                next.diagnoses[watch.id]?.eventID = eventID
                next.diagnoses[watch.id]?.eventStatus = "已命中，待上传"
            }
            try save(next)
            if !configuring { Task { await self.flushOutbox() } }
        } catch { status = "设备事件暂未保存，请重新同步。" }
    }

    private func flushOutbox(excluding previous: Set<UUID> = []) async {
        guard !uploadInFlight, !receiptInFlight, let activeDevice = device, !local.outbox.isEmpty else { return }
        uploadInFlight = true
        let revision = local.revision
        let initial = Set(local.outbox.map(\.id))
        defer {
            uploadInFlight = false
            // A second region can fire during a request. Drain only new arrivals,
            // leaving unconfirmed entries to the existing bounded retry policy.
            if device == activeDevice, local.revision == revision,
               local.outbox.contains(where: { !initial.contains($0.id) }) {
                Task { await flushOutbox(excluding: initial) }
            }
        }
        var remaining = initial.subtracting(previous)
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
                            item.matchedSubscriptions == 0 ? "上传收据 · 无匹配任务" : "上传收据 · 匹配 \(item.matchedSubscriptions ?? 0) 项"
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
        guard let place = locatingPlace else { return }
        locatingPlace = nil
        guard let coordinate = locations.last?.coordinate, manager.authorizationStatus == .authorizedAlways else { return }
        do {
            var next = local
            switch place {
            case .home:
                next.homeLatitude = coordinate.latitude
                next.homeLongitude = coordinate.longitude
                next.locationDays.removeAll()
            case .work:
                next.workLatitude = coordinate.latitude
                next.workLongitude = coordinate.longitude
            }
            try save(next)
            let changed = Set(watches.filter { $0.rule.place == place }.map(regionKey))
            for region in manager.monitoredRegions where changed.contains(region.identifier) { manager.stopMonitoring(for: region) }
            startedRegions.subtract(changed)
            objectWillChange.send()
            Task { await activate() }
        } catch { status = "未能保存\(place.title)附近的围栏。" }
    }

    func locationManager(_ manager: CLLocationManager, didFailWithError error: Error) {
        locatingPlace = nil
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
        handleRegion(region, departure: false)
    }

    func locationManager(_ manager: CLLocationManager, didExitRegion region: CLRegion) {
        handleRegion(region, departure: true)
    }

    private func handleRegion(_ region: CLRegion, departure: Bool) {
        guard region.identifier.hasPrefix(prefix), locationReady, let circle = region as? CLCircularRegion else { return }
        if user == nil, let cached = try? identity.cachedDeviceForLocalRules(), let registered = cached.deviceID {
            try? openLocalRules(account: cached.userID, deviceID: registered)
        }
        guard let watch = watches.first(where: { regionKey($0) == region.identifier && $0.expiresAtMs > nowMs }),
              watch.rule.isDeparture == departure,
              let place = watch.rule.place, let center = center(for: place),
              center.latitude == circle.center.latitude, center.longitude == circle.center.longitude,
              let calendar = localCalendar(watch) else { return }
        let uuid = watch.id
        startedRegions.insert(region.identifier)
        do {
            var next = local
            let now = Date()
            if next.diagnoses[uuid] == nil {
                next.diagnoses[uuid] = RuleDiagnosis(evaluationRevision: watch.evaluationRevision, checkedAt: now)
            }
            if departure {
                guard let cutoff = watch.effectiveFromMs, now.timeIntervalSince1970.milliseconds >= cutoff else { return }
                if let last = next.diagnoses[uuid]?.lastExit, now.timeIntervalSince(last) < 600 { return }
                guard next.outbox.count < 128 else { status = "待上传事件已满，请立即检查同步状态。"; return }
                let event = RuleEvent(eventId: UUID(), watchInstanceId: uuid, configRevision: next.revision,
                                      occurredAtMs: now.timeIntervalSince1970.milliseconds,
                                      windowKey: UUID().uuidString.lowercased(), data: ["matched": true])
                next.outbox.append(event)
                next.diagnoses[uuid]?.lastExit = now
                next.diagnoses[uuid]?.eventID = event.id
                next.diagnoses[uuid]?.eventStatus = "已命中，待上传"
            } else {
                next.locationDays[uuid.uuidString] = day(now, calendar: calendar)
                next.diagnoses[uuid]?.lastEntry = now
            }
            try save(next)
            if departure {
                Task { await flushOutbox() }
            } else {
                Task { await evaluate() }
            }
        } catch { status = "未能保存本次围栏事件。" }
    }

    #if UI_TESTING
    var departureFixture: Bool { ProcessInfo.processInfo.environment["PERSONAL_AGENT_UI_DEPARTURE"] == "work" }

    func simulateDeparture(_ watch: WatchDefinition) {
        guard departureFixture, let center = center(for: .work) else { return }
        let region = CLCircularRegion(center: center, radius: 200, identifier: regionKey(watch))
        locationManager(location, didExitRegion: region)
        locationManager(location, didExitRegion: region)
    }
    #endif
}

struct PlaceSetup: View {
    @ObservedObject var deviceRules: DeviceRules
    let place: ReminderPlace

    var body: some View {
        Text(deviceRules.setupStatus(for: place)).font(.footnote).foregroundStyle(AppStyle.secondaryText)
        if !deviceRules.locationReady {
            Button("设置定位权限") { deviceRules.authorizeLocation() }
        }
        Button("将当前位置设为\(place.title)") { deviceRules.setPlace(place) }
            .disabled(!deviceRules.locationReady)
    }
}

struct DeviceRulePanel: View {
    @ObservedObject var deviceRules: DeviceRules
    var body: some View {
        Form {
            Section {
                Button("允许读取步数") { Task { await deviceRules.authorizeHealth() } }
                Button("设置定位权限") { deviceRules.authorizeLocation() }
                Button("将当前位置设为家") { deviceRules.setPlace(.home) }
                Button("将当前位置设为公司") { deviceRules.setPlace(.work) }
                Button("立即检查") { Task { await deviceRules.checkNow() } }
                    .accessibilityIdentifier("device-rules.check")
            }
            if !deviceRules.status.isEmpty { Text(deviceRules.status).foregroundStyle(AppStyle.secondaryText) }
            ForEach(deviceRules.watches) { watch in
                Section {
                    RuleDiagnosisRows(watch: watch, deviceRules: deviceRules)
                } header: {
                    Text(watch.rule.descriptionText)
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
        #if UI_TESTING
        if deviceRules.departureFixture && watch.rule.isDeparture {
            Button("模拟两次离开") { deviceRules.simulateDeparture(watch) }
        }
        #endif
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
            if let date = diagnosis.lastExit {
                LabeledContent("最近离开围栏", value: date.formatted(date: .abbreviated, time: .shortened))
            }
            if let status = diagnosis.eventStatus { Text(status).accessibilityIdentifier("device-rules.report-result") }
        }
    }
}
