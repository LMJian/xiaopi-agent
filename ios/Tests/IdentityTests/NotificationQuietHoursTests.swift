import Foundation
import XCTest
@testable import Identity

final class NotificationQuietHoursTests: XCTestCase {
    private func isQuiet(_ instant: String, start: String?, end: String?) throws -> Bool {
        let hours = NotificationQuietHours(timeZone: "America/New_York", quietStart: start, quietEnd: end)
        return hours.contains(try XCTUnwrap(ISO8601DateFormatter().date(from: instant)))
    }

    func testOvernightAndSpringForward() throws {
        // 22:00 inclusive, spring clock jumps directly from 01:59 to 03:00.
        XCTAssertFalse(try isQuiet("2027-03-14T02:59:00Z", start: "22:00", end: "03:00"))
        XCTAssertTrue(try isQuiet("2027-03-14T03:00:00Z", start: "22:00", end: "03:00"))
        XCTAssertTrue(try isQuiet("2027-03-14T06:59:00Z", start: "22:00", end: "03:00"))
        XCTAssertFalse(try isQuiet("2027-03-14T07:00:00Z", start: "22:00", end: "03:00"))
    }

    func testBothOccurrencesOfRepeatedHourAndDisabledRule() throws {
        for date in ["2027-11-07T05:30:00Z", "2027-11-07T06:30:00Z"] {
            XCTAssertTrue(try isQuiet(date, start: "01:00", end: "02:00"))
            XCTAssertFalse(try isQuiet(date, start: nil, end: nil))
        }
    }
}
