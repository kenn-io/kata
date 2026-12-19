import Foundation

/// Formats EventKit date components without changing a date-only reminder's day.
///
/// EventKit omits the time fields for an all-day reminder. Treating those
/// components as midnight in the operator's current timezone can shift the
/// date when the wire value is converted to UTC. Date-only values are instead
/// anchored at UTC midnight; timed values retain their supplied timezone (or
/// the operator timezone when EventKit omitted it).
public enum ReminderDateFormatting {
    public static func string(from components: DateComponents, currentTimeZone: TimeZone = .current) -> String? {
        let hasTime = components.hour != nil || components.minute != nil ||
            components.second != nil || components.nanosecond != nil
        var calendar = Calendar(identifier: .gregorian)
        var normalized = components
        if hasTime {
            calendar.timeZone = components.timeZone ?? currentTimeZone
        } else {
            calendar.timeZone = TimeZone(secondsFromGMT: 0)!
            // DateComponents.timeZone takes precedence in Calendar.date(from:),
            // so clear it when anchoring an all-day value at UTC midnight.
            normalized.timeZone = nil
        }
        guard let date = calendar.date(from: normalized) else { return nil }
        return string(from: date)
    }

    public static func string(from date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        formatter.timeZone = TimeZone(secondsFromGMT: 0)
        return formatter.string(from: date)
    }
}
