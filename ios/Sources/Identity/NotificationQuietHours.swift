import Foundation

public struct NotificationQuietHours: Decodable {
    let timeZone: String
    let quietStart: String?
    let quietEnd: String?

    public func contains(_ date: Date) -> Bool {
        guard let start = quietStart, let end = quietEnd, !start.isEmpty, !end.isEmpty else { return false }
        guard let zone = TimeZone(identifier: timeZone) else { return true }
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = zone
        let time = String(format: "%02d:%02d", calendar.component(.hour, from: date), calendar.component(.minute, from: date))
        return start < end ? (start <= time && time < end) : (time >= start || time < end)
    }
}
