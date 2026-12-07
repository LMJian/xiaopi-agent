import CoreLocation
import CryptoKit
import HealthKit
import Identity
import SwiftUI
import UIKit

struct RuleLeaf: Codable {
    let id: String
    let kind: String
    let value: Int64?
    let placeRef: String?
}
struct WatchRule: Codable {
    struct Window: Codable { let kind: String; let timeZone: String }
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
private struct EventBatchItem: Decodable { let id: UUID; let status: String; let retryable: Bool; let code: String? }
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
    var homeLatitude: Double?
    var homeLongitude: Double?
}

@MainActor
final class DeviceRules: NSObject, ObservableObject, @preconcurrency CLLocationManagerDelegate {
    @Published private(set) var status = ""
    @Published private(set) var watches: [WatchDefinition] = []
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
    }

    private func loadConfiguration(since: Int64, attempt: UUID) async throws {
        let data = try await identity.productRequest("GET", devicePath("/listeners?since_revision=\(since)"), device: true)
        guard activation == attempt else { return }
        let update = try productDecode(ListenerSnapshot.self, from: data)
        guard update.revision >= local.revision, update.upserts.count <= 16,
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
        if local.canonicalConfig != nil && update.revision == local.revision {
            guard computed == local.digest else { throw IdentityError.response }
            return
        }
        var next = local
        next.revision = update.revision
        next.digest = computed
        next.canonicalConfig = canonical
        next.watches = try productDecode([WatchDefinition].self, from: canonical)
        next.pendingReceipt = nil
        try save(next)
    }

    func authorize() async {
        guard UIApplication.shared.applicationState == .active else { return }
        do {
            if HKHealthStore.isHealthDataAvailable(), let steps = HKQuantityType.quantityType(forIdentifier: .stepCount) {
                try await health.requestAuthorization(toShare: [], read: [steps])
            }
            if location.authorizationStatus == .notDetermined { location.requestWhenInUseAuthorization() }
            else if location.authorizationStatus == .authorizedWhenInUse { location.requestAlwaysAuthorization() }
            await activate()
        } catch {
            status = "请检查步骤读取和定位权限设置。"
        }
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
    }

    private var nowMs: Int64 { Int64(Date().timeIntervalSince1970 * 1000) }

    private func install() async throws {
        let valid = watches.filter { $0.expiresAtMs > nowMs }
        let needsSteps = valid.contains { $0.rule.conditions.contains { $0.kind == "health.daily_steps" } }
        if needsSteps && observer == nil, let steps = HKQuantityType.quantityType(forIdentifier: .stepCount),
           HKHealthStore.isHealthDataAvailable() {
            let query = HKObserverQuery(sampleType: steps, predicate: nil) { [weak self] _, completion, error in
                Task { @MainActor in
                    defer { completion() }
                    guard error == nil else { return }
                    await self?.evaluate()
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
            let supportsHealth = !watch.rule.conditions.contains { $0.kind == "health.daily_steps" } || observer != nil
            let supportsLocation = !watch.rule.conditions.contains { $0.kind == "location.entered" } ||
                (location.authorizationStatus == .authorizedAlways && startedRegions.contains(prefix + watch.id.uuidString))
            let running = supportsHealth && supportsLocation && watch.expiresAtMs > nowMs
            let failed = failedRegions.contains(prefix + watch.id.uuidString)
            return RuleReceipt.Item(watchInstanceId: watch.id, state: running ? "running" : (failed ? "failed" : "blocked"),
                                    reason: running ? nil : "check_local_permission_or_configuration")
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
        let revision = local.revision
        let encoder = JSONEncoder()
        encoder.keyEncodingStrategy = .convertToSnakeCase
        repeat {
            receiptDirty = false
            var next = local
            let request: RuleReceipt
            if let pending = next.pendingReceipt {
                request = pending
            } else {
                next.receiptSeq += 1
                request = RuleReceipt(receiptSeq: next.receiptSeq, installedRevision: revision, watchResults: watchResults())
                next.pendingReceipt = request
                try save(next)
            }
            _ = try await identity.productRequest("POST", devicePath("/listeners/receipts"), payload: encoder.encode(request), device: true)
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

    private func countSteps(since start: Date, end: Date) async -> Double? {
        guard let steps = HKQuantityType.quantityType(forIdentifier: .stepCount), observer != nil else { return nil }
        let range = HKQuery.predicateForSamples(withStart: start, end: end)
        let descriptor = HKStatisticsQueryDescriptor(predicate: .quantitySample(type: steps, predicate: range),
                                                     options: .cumulativeSum)
        let result = try? await descriptor.result(for: health)
        return result?.sumQuantity()?.doubleValue(for: .count())
    }

    private func evaluate() async {
        guard !checking, let owner = user, let currentDevice = device else { return }
        checking = true
        defer { checking = false }
        let now = Date()
        let observedAt = Int64(now.timeIntervalSince1970 * 1000)
        let revision = local.revision
        let active = watches.filter { $0.expiresAtMs > observedAt }
        var ready: [(WatchDefinition, String)] = []
        var cachedCounts: [Date: Double] = [:]
        for watch in active {
            guard let calendar = localCalendar(watch) else { continue }
            let today = day(now, calendar: calendar)
            let key = watch.id.uuidString + ":" + String(watch.evaluationRevision)
            if local.emitted[key] == today { continue }
            var met = true
            for leaf in watch.rule.conditions {
                if leaf.kind == "location.entered" {
                    if location.authorizationStatus != .authorizedAlways || local.locationDays[watch.id.uuidString] != today { met = false }
                } else if leaf.kind == "health.daily_steps" {
                    let start = calendar.startOfDay(for: now)
                    if cachedCounts[start] == nil { cachedCounts[start] = await countSteps(since: start, end: now) }
                    if let count = cachedCounts[start], let threshold = leaf.value {
                        if count < Double(threshold) { met = false }
                    } else { met = false }
                } else { met = false }
            }
            if met { ready.append((watch, today)) }
        }
        guard user == owner, device == currentDevice, local.revision == revision else { return }
        do {
            var next = local
            next.outbox.removeAll { nowMs - $0.occurredAtMs > 86_400_000 }
            for (watch, today) in ready {
                guard next.outbox.count < 128 else { break }
                let key = watch.id.uuidString + ":" + String(watch.evaluationRevision)
                if next.emitted[key] == today { continue }
                next.emitted[key] = today
                next.outbox.append(RuleEvent(eventId: UUID(), watchInstanceId: watch.id, configRevision: revision,
                                            occurredAtMs: observedAt, windowKey: today, data: ["matched": true]))
            }
            try save(next)
            if !configuring { await flushOutbox() }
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
                let reply = try JSONDecoder().decode([EventBatchItem].self, from: data)
                guard device == activeDevice else { return }

                let acknowledged = Set(reply.filter {
                    requested.contains($0.id) && ($0.status == "accepted" || $0.status == "duplicate" || ($0.status == "rejected" && !$0.retryable))
                }.map(\.id))
                var next = local
                next.outbox.removeAll { acknowledged.contains($0.id) }
                try save(next)
                if reply.contains(where: { requested.contains($0.id) && $0.status == "rejected" && !$0.retryable }) {
                    status = "部分事件已过期或不再符合当前配置。"
                }
            }
        } catch {
            status = "事件已保存，等待网络恢复后再上传。"
        }
    }

    func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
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
            next.locationDays[uuid.uuidString] = day(Date(), calendar: calendar)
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
                Button("设置健康和定位权限") { Task { await deviceRules.authorize() } }
                Button("将当前位置设为家") { deviceRules.setHome() }
                Button("同步监听规则") { Task { await deviceRules.activate() } }
            }
            if !deviceRules.status.isEmpty { Text(deviceRules.status).foregroundStyle(.secondary) }
            ForEach(deviceRules.watches) { watch in
                Text(watch.rule.conditions.map { $0.kind == "health.daily_steps" ? "当天步数" : "进入家附近" }.joined(separator: " 且 "))
            }
        }
        .navigationTitle("设备监听")
        .task { await deviceRules.activate() }
    }
}
