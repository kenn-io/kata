//go:build darwin && cgo

#import <EventKit/EventKit.h>
#import <Foundation/Foundation.h>

#include <dispatch/dispatch.h>
#include <stdlib.h>
#include <string.h>

enum {
    KataRemindersOK = 0,
    KataRemindersPermissionDenied = 1,
    KataRemindersUnavailable = 2,
    KataRemindersListNotFound = 3,
    KataRemindersReminderNotFound = 4,
    KataRemindersUnsupported = 5,
    KataRemindersPartial = 6,
    KataRemindersWriteFailed = 7,
};

static const NSTimeInterval KataRemindersCallbackTimeout = 30.0;
static const NSUInteger KataRemindersMaxPayloadBytes = 8 << 20;

// Keep the daemon self-identifying when it is launched directly. This is a
// Mach-O embedded plist, not a separate app bundle or helper process.
__attribute__((used, section("__TEXT,__info_plist")))
static const unsigned char KataRemindersInfoPlist[] =
    "<?xml version=\"1.0\" encoding=\"UTF-8\"?>"
    "<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" "
    "\"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">"
    "<plist version=\"1.0\"><dict>"
    "<key>CFBundleIdentifier</key><string>io.kenn.kata.reminders</string>"
    "<key>CFBundleName</key><string>Kata</string>"
    "<key>CFBundleDisplayName</key><string>Kata</string>"
    "<key>NSRemindersUsageDescription</key><string>Kata uses the selected Reminders list to import tasks and, when enabled, update completion status.</string>"
    "<key>NSRemindersFullAccessUsageDescription</key><string>Kata uses the selected Reminders list to import tasks and, when enabled, update completion status.</string>"
    "</dict></plist>";

static void kata_set_error(int *error_code, int code) {
    if (error_code != NULL) {
        *error_code = code;
    }
}

static BOOL kata_is_nonempty(NSString *value) {
    return value != nil && value.length > 0;
}

static NSString *kata_string(const char *value) {
    if (value == NULL) {
        return nil;
    }
    return [NSString stringWithUTF8String:value];
}

static BOOL kata_is_allowed_action(NSString *action) {
    return [action isEqualToString:@"authorize"] ||
           [action isEqualToString:@"lists"] ||
           [action isEqualToString:@"snapshot"] ||
           [action isEqualToString:@"get"] ||
           [action isEqualToString:@"set_completed"] ||
           [action isEqualToString:@"create"];
}

static BOOL kata_wait_for_signal(dispatch_semaphore_t semaphore) {
    dispatch_time_t deadline = dispatch_time(
        DISPATCH_TIME_NOW,
        (int64_t)(KataRemindersCallbackTimeout * NSEC_PER_SEC));
    return dispatch_semaphore_wait(semaphore, deadline) == 0;
}

static BOOL kata_has_full_access(void) {
    return [EKEventStore authorizationStatusForEntityType:EKEntityTypeReminder] == EKAuthorizationStatusFullAccess;
}

static BOOL kata_authorize(EKEventStore *store, int *error_code) {
    if (kata_has_full_access()) {
        return YES;
    }

    // Only the explicit authorize action calls this function. Runtime reads
    // and writes use kata_require_access and never trigger a permission prompt.
    if ([EKEventStore authorizationStatusForEntityType:EKEntityTypeReminder] != EKAuthorizationStatusNotDetermined) {
        kata_set_error(error_code, KataRemindersPermissionDenied);
        return NO;
    }

    dispatch_semaphore_t semaphore = dispatch_semaphore_create(0);
    __block BOOL granted = NO;
    [store requestFullAccessToRemindersWithCompletion:^(BOOL access_granted, NSError *error) {
        granted = access_granted && error == nil;
        dispatch_semaphore_signal(semaphore);
    }];
    if (!kata_wait_for_signal(semaphore)) {
        kata_set_error(error_code, KataRemindersUnavailable);
        return NO;
    }
    if (!granted || !kata_has_full_access()) {
        kata_set_error(error_code, KataRemindersPermissionDenied);
        return NO;
    }
    return YES;
}

static BOOL kata_require_access(int *error_code) {
    if (kata_has_full_access()) {
        return YES;
    }
    // In particular, do not call requestFullAccessToReminders here. Polling a
    // daemon or a background job must never put a TCC prompt on screen.
    kata_set_error(error_code, KataRemindersPermissionDenied);
    return NO;
}

static NSDate *kata_date_from_components(NSDateComponents *components) {
    if (components == nil) {
        return nil;
    }

    BOOL has_time = components.hour != NSDateComponentUndefined ||
                    components.minute != NSDateComponentUndefined ||
                    components.second != NSDateComponentUndefined ||
                    components.nanosecond != NSDateComponentUndefined;
    NSCalendar *calendar = [[NSCalendar alloc] initWithCalendarIdentifier:NSCalendarIdentifierGregorian];
    NSDateComponents *normalized = [components copy];
    if (has_time) {
        calendar.timeZone = components.timeZone ?: [NSTimeZone localTimeZone];
    } else {
        // EventKit date-only values omit time fields. Anchor them at UTC
        // midnight so converting to wire UTC does not shift the calendar day.
        calendar.timeZone = [NSTimeZone timeZoneForSecondsFromGMT:0];
        normalized.timeZone = nil;
    }
    return [calendar dateFromComponents:normalized];
}

static NSString *kata_date_string(NSDate *date) {
    if (date == nil) {
        return nil;
    }
    NSISO8601DateFormatter *formatter = [[NSISO8601DateFormatter alloc] init];
    formatter.formatOptions = NSISO8601DateFormatWithInternetDateTime | NSISO8601DateFormatWithFractionalSeconds;
    formatter.timeZone = [NSTimeZone timeZoneForSecondsFromGMT:0];
    return [formatter stringFromDate:date];
}

static NSDictionary *kata_make_list(EKCalendar *calendar, int *error_code) {
    NSString *identifier = calendar.calendarIdentifier;
    NSString *name = calendar.title ?: @"";
    if (!kata_is_nonempty(identifier) || name.length > (1 << 20) || [identifier rangeOfString:@"\0"].location != NSNotFound || [name rangeOfString:@"\0"].location != NSNotFound) {
        kata_set_error(error_code, KataRemindersPartial);
        return nil;
    }
    return @{
        @"id": identifier,
        @"name": name,
        @"can_write": @(calendar.allowsContentModifications),
    };
}

// This is display text only. EventKit owns the next occurrence, including
// any custom selectors, exceptions, timezone and end conditions.
static NSString *kata_repeat_summary(NSArray<EKRecurrenceRule *> *rules) {
    if (rules.count == 0) return @"";
    EKRecurrenceRule *rule = rules.firstObject;
    if (rules.count != 1 || rule.interval < 1 || rule.daysOfTheWeek.count ||
        rule.daysOfTheMonth.count || rule.daysOfTheYear.count || rule.monthsOfTheYear.count ||
        rule.weeksOfTheYear.count || rule.setPositions.count) {
        return @"custom schedule";
    }
    NSString *unit;
    switch (rule.frequency) {
        case EKRecurrenceFrequencyDaily: unit = @"day"; break;
        case EKRecurrenceFrequencyWeekly: unit = @"week"; break;
        case EKRecurrenceFrequencyMonthly: unit = @"month"; break;
        case EKRecurrenceFrequencyYearly: unit = @"year"; break;
        default: return @"custom schedule";
    }
    return rule.interval == 1 ? [@"every " stringByAppendingString:unit]
                             : [NSString stringWithFormat:@"every %ld %@s", (long)rule.interval, unit];
}

static NSDictionary *kata_make_reminder(EKReminder *item, int *error_code) {
    NSString *identifier = item.calendarItemIdentifier;
    NSString *list_id = item.calendar.calendarIdentifier;
    if (!kata_is_nonempty(identifier) || !kata_is_nonempty(list_id) ||
        [identifier rangeOfString:@"\0"].location != NSNotFound ||
        [list_id rangeOfString:@"\0"].location != NSNotFound) {
        kata_set_error(error_code, KataRemindersPartial);
        return nil;
    }

    NSInteger priority = item.priority;
    if (priority < 0 || priority > 9) {
        kata_set_error(error_code, KataRemindersPartial);
        return nil;
    }

    NSDate *due_date = kata_date_from_components(item.dueDateComponents);
    NSDate *start_date = kata_date_from_components(item.startDateComponents);
    if ((item.dueDateComponents != nil && due_date == nil) ||
        (item.startDateComponents != nil && start_date == nil)) {
        kata_set_error(error_code, KataRemindersPartial);
        return nil;
    }

    NSString *due_at = kata_date_string(due_date);
    NSString *start_at = kata_date_string(start_date);
    NSString *created_at = kata_date_string(item.creationDate);
    NSString *updated_at = kata_date_string(item.lastModifiedDate);
    NSString *url = item.URL.absoluteString ?: @"";
    NSString *title = item.title ?: @"";
    NSString *notes = item.notes ?: @"";
    if ([title rangeOfString:@"\0"].location != NSNotFound || [notes rangeOfString:@"\0"].location != NSNotFound) {
        kata_set_error(error_code, KataRemindersPartial);
        return nil;
    }

    return @{
        @"id": identifier,
        @"list_id": list_id,
        @"title": title,
        @"notes": notes,
        @"completed": [NSNumber numberWithBool:item.isCompleted],
        @"priority": @(priority),
        @"due_at": due_at ?: [NSNull null],
        @"start_at": start_at ?: [NSNull null],
        @"repeat_summary": kata_repeat_summary(item.recurrenceRules),
        @"is_recurring": [NSNumber numberWithBool:((item.recurrenceRules ?: @[]).count > 0)],
        @"created_at": created_at ?: [NSNull null],
        @"updated_at": updated_at ?: [NSNull null],
        @"url": url,
    };
}

static EKCalendar *kata_calendar(EKEventStore *store, NSString *list_id, int *error_code) {
    if (!kata_is_nonempty(list_id)) {
        kata_set_error(error_code, KataRemindersListNotFound);
        return nil;
    }
    for (EKCalendar *calendar in [store calendarsForEntityType:EKEntityTypeReminder]) {
        if ([calendar.calendarIdentifier isEqualToString:list_id]) {
            return calendar;
        }
    }
    kata_set_error(error_code, KataRemindersListNotFound);
    return nil;
}

static EKReminder *kata_reminder(EKEventStore *store, NSString *list_id, NSString *reminder_id, int *error_code) {
    if (!kata_is_nonempty(reminder_id)) {
        kata_set_error(error_code, KataRemindersReminderNotFound);
        return nil;
    }
    EKCalendarItem *value = [store calendarItemWithIdentifier:reminder_id];
    if (![value isKindOfClass:[EKReminder class]] ||
        ![value.calendar.calendarIdentifier isEqualToString:list_id]) {
        kata_set_error(error_code, KataRemindersReminderNotFound);
        return nil;
    }
    return (EKReminder *)value;
}

static NSData *kata_json(id object, int *error_code) {
    NSError *error = nil;
    if (![NSJSONSerialization isValidJSONObject:object]) {
        kata_set_error(error_code, KataRemindersPartial);
        return nil;
    }
    NSData *data = [NSJSONSerialization dataWithJSONObject:object options:0 error:&error];
    if (data == nil || error != nil) {
        kata_set_error(error_code, KataRemindersPartial);
        return nil;
    }
    return data;
}

static void *kata_copy_data(NSData *data, size_t *out_len, int *error_code) {
    if (data == nil || out_len == NULL) {
        kata_set_error(error_code, KataRemindersPartial);
        return NULL;
    }
    if (data.length > KataRemindersMaxPayloadBytes) {
        kata_set_error(error_code, KataRemindersPartial);
        return NULL;
    }
    void *value = malloc(data.length);
    if (value == NULL && data.length != 0) {
        kata_set_error(error_code, KataRemindersUnavailable);
        return NULL;
    }
    if (data.length != 0) {
        memcpy(value, data.bytes, data.length);
    }
    *out_len = data.length;
    return value;
}

static void *kata_lists(EKEventStore *store, size_t *out_len, int *error_code) {
    NSArray<EKCalendar *> *calendars = [store calendarsForEntityType:EKEntityTypeReminder];
    NSMutableArray *lists = [NSMutableArray arrayWithCapacity:calendars.count];
    for (EKCalendar *calendar in calendars) {
        NSDictionary *list = kata_make_list(calendar, error_code);
        if (list == nil) {
            return NULL;
        }
        [lists addObject:list];
    }
    [lists sortUsingComparator:^NSComparisonResult(NSDictionary *left, NSDictionary *right) {
        return [left[@"id"] compare:right[@"id"]];
    }];
    return kata_copy_data(kata_json(lists, error_code), out_len, error_code);
}

static void *kata_snapshot(EKEventStore *store, NSString *list_id, size_t *out_len, int *error_code) {
    EKCalendar *calendar = kata_calendar(store, list_id, error_code);
    if (calendar == nil) {
        return NULL;
    }

    NSPredicate *predicate = [store predicateForRemindersInCalendars:@[calendar]];
    dispatch_semaphore_t semaphore = dispatch_semaphore_create(0);
    __block NSArray<EKReminder *> *values = nil;
    [store fetchRemindersMatchingPredicate:predicate completion:^(NSArray<EKReminder *> *reminders) {
        values = reminders;
        dispatch_semaphore_signal(semaphore);
    }];
    if (!kata_wait_for_signal(semaphore)) {
        kata_set_error(error_code, KataRemindersUnavailable);
        return NULL;
    }
    if (values == nil) {
        kata_set_error(error_code, KataRemindersPartial);
        return NULL;
    }

    NSMutableArray *reminders = [NSMutableArray arrayWithCapacity:values.count];
    for (EKReminder *item in values) {
        if (![item.calendar.calendarIdentifier isEqualToString:list_id]) {
            kata_set_error(error_code, KataRemindersPartial);
            return NULL;
        }
        NSDictionary *reminder = kata_make_reminder(item, error_code);
        if (reminder == nil) {
            return NULL;
        }
        [reminders addObject:reminder];
    }
    [reminders sortUsingComparator:^NSComparisonResult(NSDictionary *left, NSDictionary *right) {
        return [left[@"id"] compare:right[@"id"]];
    }];
    NSDictionary *list = kata_make_list(calendar, error_code);
    if (list == nil) {
        return NULL;
    }
    NSDictionary *snapshot = @{
        @"list": list,
        @"reminders": reminders,
        @"complete": @YES,
    };
    return kata_copy_data(kata_json(snapshot, error_code), out_len, error_code);
}

static void *kata_get(EKEventStore *store, NSString *list_id, NSString *reminder_id, size_t *out_len, int *error_code) {
    if (kata_calendar(store, list_id, error_code) == nil) {
        return NULL;
    }
    EKReminder *item = kata_reminder(store, list_id, reminder_id, error_code);
    if (item == nil) {
        return NULL;
    }
    return kata_copy_data(kata_json(kata_make_reminder(item, error_code), error_code), out_len, error_code);
}

static void *kata_set_completed(EKEventStore *store, NSString *list_id, NSString *reminder_id, BOOL completed, size_t *out_len, int *error_code) {
    EKCalendar *calendar = kata_calendar(store, list_id, error_code);
    if (calendar == nil) {
        return NULL;
    }
    if (!calendar.allowsContentModifications) {
        kata_set_error(error_code, KataRemindersPermissionDenied);
        return NULL;
    }
    EKReminder *item = kata_reminder(store, list_id, reminder_id, error_code);
    if (item == nil) {
        return NULL;
    }
    if ((item.recurrenceRules ?: @[]).count > 0) {
        kata_set_error(error_code, KataRemindersUnsupported);
        return NULL;
    }
    item.completed = completed;
    NSError *save_error = nil;
    if (![store saveReminder:item commit:YES error:&save_error]) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }

    EKReminder *readback = kata_reminder(store, list_id, reminder_id, error_code);
    if (readback == nil) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }
    if (readback.completed != completed) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }
    NSDictionary *reminder = kata_make_reminder(readback, error_code);
    if (reminder == nil) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }
    return kata_copy_data(kata_json(reminder, error_code), out_len, error_code);
}

static void *kata_create(EKEventStore *store, NSString *list_id, NSString *title, NSString *notes, size_t *out_len, int *error_code) {
    EKCalendar *calendar = kata_calendar(store, list_id, error_code);
    if (calendar == nil) {
        return NULL;
    }
    if (!calendar.allowsContentModifications) {
        kata_set_error(error_code, KataRemindersPermissionDenied);
        return NULL;
    }
    if (!kata_is_nonempty(title) || title.length > (1 << 20) || notes.length > (1 << 20)) {
        kata_set_error(error_code, KataRemindersUnsupported);
        return NULL;
    }

    EKReminder *item = [EKReminder reminderWithEventStore:store];
    item.calendar = calendar;
    item.title = title;
    item.notes = notes ?: @"";
    NSError *save_error = nil;
    if (![store saveReminder:item commit:YES error:&save_error]) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }
    NSString *identifier = item.calendarItemIdentifier;
    if (!kata_is_nonempty(identifier)) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }

    EKReminder *readback = kata_reminder(store, list_id, identifier, error_code);
    if (readback == nil) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }
    NSString *readback_notes = readback.notes ?: @"";
    if (![readback.title isEqualToString:title] || ![readback_notes isEqualToString:(notes ?: @"")]) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }
    NSDictionary *reminder = kata_make_reminder(readback, error_code);
    if (reminder == nil) {
        kata_set_error(error_code, KataRemindersWriteFailed);
        return NULL;
    }
    return kata_copy_data(kata_json(reminder, error_code), out_len, error_code);
}

void *kata_reminders_eventkit_call(const char *action_value,
                                   const char *list_id_value,
                                   const char *reminder_id_value,
                                   const char *title_value,
                                   const char *notes_value,
                                   int completed_value,
                                   size_t *out_len,
                                   int *error_code) {
    if (out_len != NULL) {
        *out_len = 0;
    }
    kata_set_error(error_code, KataRemindersOK);

    @autoreleasepool {
        NSString *action = kata_string(action_value);
        NSString *list_id = kata_string(list_id_value);
        NSString *reminder_id = kata_string(reminder_id_value);
        NSString *title = kata_string(title_value);
        NSString *notes = kata_string(notes_value);
        if (!kata_is_allowed_action(action)) {
            kata_set_error(error_code, KataRemindersUnsupported);
            return NULL;
        }

        BOOL completed = completed_value != 0;
        if (!@available(macOS 14.0, *)) {
            kata_set_error(error_code, KataRemindersUnsupported);
            return NULL;
        }
        if ([action isEqualToString:@"authorize"]) {
            EKEventStore *store = [[EKEventStore alloc] init];
            if (!kata_authorize(store, error_code)) {
                return NULL;
            }
            return NULL;
        }
        if (!kata_require_access(error_code)) {
            return NULL;
        }
        EKEventStore *store = [[EKEventStore alloc] init];
        if ([action isEqualToString:@"lists"]) {
            return kata_lists(store, out_len, error_code);
        }
        if ([action isEqualToString:@"snapshot"]) {
            return kata_snapshot(store, list_id, out_len, error_code);
        }
        if ([action isEqualToString:@"get"]) {
            return kata_get(store, list_id, reminder_id, out_len, error_code);
        }
        if ([action isEqualToString:@"set_completed"]) {
            return kata_set_completed(store, list_id, reminder_id, completed, out_len, error_code);
        }
        if ([action isEqualToString:@"create"]) {
            return kata_create(store, list_id, title, notes ?: @"", out_len, error_code);
        }
        kata_set_error(error_code, KataRemindersUnsupported);
        return NULL;
    }
}

void kata_reminders_eventkit_free(void *value) {
    free(value);
}
