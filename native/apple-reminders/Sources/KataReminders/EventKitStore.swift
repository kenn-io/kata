import EventKit
import Foundation
import KataRemindersCore

final class EventKitReminderStore: ReminderStore {
    private let eventStore: EKEventStore

    init(eventStore: EKEventStore = EKEventStore()) {
        self.eventStore = eventStore
    }

    func authorize() throws {
        guard #available(macOS 14.0, *) else {
            throw ReminderStoreError.unsupported
        }
        if authorizationIsFull {
            return
        }

        let granted: Bool
        do {
            granted = try waitForResult { (completion: @escaping @Sendable (Result<Bool, Error>) -> Void) in
                eventStore.requestFullAccessToReminders { granted, error in
                    if error != nil {
                        completion(.success(false))
                    } else {
                        completion(.success(granted))
                    }
                }
            }
        } catch {
            throw ReminderStoreError.permissionDenied
        }
        guard granted, authorizationIsFull else {
            throw ReminderStoreError.permissionDenied
        }
    }

    func lists() throws -> [ReminderList] {
        try requireFullAccess()
        return eventStore.calendars(for: .reminder).map(makeList).sorted { $0.id < $1.id }
    }

    func list(id: String) throws -> ReminderList {
        try requireFullAccess()
        guard let calendar = eventStore.calendars(for: .reminder).first(where: { $0.calendarIdentifier == id }) else {
            throw ReminderStoreError.listNotFound
        }
        return makeList(calendar)
    }

    func reminders(in listID: String) throws -> [Reminder] {
        let calendar = try requireWritableOrReadableCalendar(id: listID, writable: false)
        let predicate = eventStore.predicateForReminders(in: [calendar])
        let values: [EKReminder] = try waitForResult { completion in
            eventStore.fetchReminders(matching: predicate) { reminders in
                guard let reminders else {
                    completion(.failure(ReminderStoreError.partial))
                    return
                }
                completion(.success(reminders))
            }
        }
        do {
            return try values.map(makeReminder).sorted { $0.id < $1.id }
        } catch let error as ReminderStoreError {
            throw error
        } catch {
            throw ReminderStoreError.partial
        }
    }

    func reminder(listID: String, id: String) throws -> Reminder {
        _ = try requireWritableOrReadableCalendar(id: listID, writable: false)
        guard let item = eventStore.calendarItem(withIdentifier: id) as? EKReminder,
              item.calendar?.calendarIdentifier == listID else {
            throw ReminderStoreError.reminderNotFound
        }
        return try makeReminder(item)
    }

    func setCompleted(listID: String, reminderID: String, completed: Bool) throws -> Reminder {
        _ = try requireWritableOrReadableCalendar(id: listID, writable: true)
        guard let item = eventStore.calendarItem(withIdentifier: reminderID) as? EKReminder,
              item.calendar?.calendarIdentifier == listID else {
            throw ReminderStoreError.reminderNotFound
        }
        guard item.recurrenceRules?.isEmpty ?? true else {
            throw ReminderStoreError.unsupported
        }
        item.isCompleted = completed
        do {
            try eventStore.save(item, commit: true)
        } catch {
            throw ReminderStoreError.writeFailed
        }
        do {
            return try makeReminder(item)
        } catch {
            throw ReminderStoreError.writeFailed
        }
    }

    func create(listID: String, title: String, notes: String) throws -> Reminder {
        let calendar = try requireWritableOrReadableCalendar(id: listID, writable: true)
        let item = EKReminder(eventStore: eventStore)
        item.calendar = calendar
        item.title = title
        item.notes = notes
        do {
            try eventStore.save(item, commit: true)
        } catch {
            throw ReminderStoreError.writeFailed
        }
        guard !item.calendarItemIdentifier.isEmpty else {
            throw ReminderStoreError.writeFailed
        }
        do {
            return try makeReminder(item)
        } catch {
            throw ReminderStoreError.writeFailed
        }
    }

    private var authorizationIsFull: Bool {
        if #available(macOS 14.0, *) {
            return EKEventStore.authorizationStatus(for: .reminder) == .fullAccess
        }
        return false
    }

    private func requireFullAccess() throws {
        guard authorizationIsFull else {
            throw ReminderStoreError.permissionDenied
        }
    }

    private func requireWritableOrReadableCalendar(id: String, writable: Bool) throws -> EKCalendar {
        try requireFullAccess()
        guard let calendar = eventStore.calendars(for: .reminder).first(where: { $0.calendarIdentifier == id }) else {
            throw ReminderStoreError.listNotFound
        }
        if writable, !calendar.allowsContentModifications {
            throw ReminderStoreError.permissionDenied
        }
        return calendar
    }

    private func makeList(_ calendar: EKCalendar) -> ReminderList {
        ReminderList(
            id: calendar.calendarIdentifier,
            name: calendar.title,
            canWrite: calendar.allowsContentModifications
        )
    }

    private func makeReminder(_ item: EKReminder) throws -> Reminder {
        let id = item.calendarItemIdentifier
        guard !id.isEmpty,
              let listID = item.calendar?.calendarIdentifier else {
            throw ReminderStoreError.partial
        }
        let priority = Int(item.priority)
        guard (0...9).contains(priority) else {
            throw ReminderStoreError.partial
        }
        return Reminder(
            id: id,
            listID: listID,
            title: item.title ?? "",
            notes: item.notes ?? "",
            completed: item.isCompleted,
            priority: priority,
            dueAt: format(item.dueDateComponents),
            startAt: format(item.startDateComponents),
            isRecurring: !(item.recurrenceRules?.isEmpty ?? true),
            updatedAt: item.lastModifiedDate.map(ReminderDateFormatting.string(from:))
        )
    }

    private func format(_ components: DateComponents?) -> String? {
        guard let components else { return nil }
        return ReminderDateFormatting.string(from: components)
    }

    private func waitForResult<T>(
        _ body: (@escaping @Sendable (Result<T, Error>) -> Void) -> Void
    ) throws -> T {
        let result = ResultBox<T>()
        let semaphore = DispatchSemaphore(value: 0)
        let deadline = Date().addingTimeInterval(30)
        body { value in
            result.set(value)
            semaphore.signal()
        }
        while semaphore.wait(timeout: .now()) != .success {
            guard Date() < deadline else { throw ReminderStoreError.unavailable }
            RunLoop.current.run(until: Date(timeIntervalSinceNow: 0.01))
        }
        switch result.value {
        case let .success(value):
            return value
        case let .failure(error as ReminderStoreError):
            throw error
        case let .failure(error):
            throw error
        case .none:
            throw ReminderStoreError.unavailable
        }
    }
}

private final class ResultBox<T>: @unchecked Sendable {
    private let lock = NSLock()
    private var storedValue: Result<T, Error>?

    var value: Result<T, Error>? {
        lock.lock()
        defer { lock.unlock() }
        return storedValue
    }

    func set(_ value: Result<T, Error>) {
        lock.lock()
        storedValue = value
        lock.unlock()
    }
}
