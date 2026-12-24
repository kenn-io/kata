#import <EventKit/EventKit.h>
#import <Foundation/Foundation.h>

@interface KataFakeCalendar : EKCalendar
@property(nonatomic, copy) NSString *fakeIdentifier;
@property(nonatomic, copy) NSString *fakeTitle;
@property(nonatomic) BOOL fakeWritable;
@end

@implementation KataFakeCalendar
- (NSString *)calendarIdentifier { return self.fakeIdentifier; }
- (NSString *)title { return self.fakeTitle; }
- (BOOL)allowsContentModifications { return self.fakeWritable; }
@end

@interface KataFakeReminder : EKReminder
@property(nonatomic, copy) NSString *fakeIdentifier;
@property(nonatomic, strong) EKCalendar *fakeCalendar;
@property(nonatomic, copy) NSString *fakeTitle;
@property(nonatomic, copy) NSString *fakeNotes;
@property(nonatomic) BOOL fakeCompleted;
@property(nonatomic) NSUInteger fakePriority;
@property(nonatomic, strong) NSDateComponents *fakeDueDateComponents;
@property(nonatomic, strong) NSDateComponents *fakeStartDateComponents;
@property(nonatomic, copy) NSArray *fakeRecurrenceRules;
@property(nonatomic, strong) NSDate *fakeCreationDate;
@property(nonatomic, strong) NSDate *fakeLastModifiedDate;
@property(nonatomic, strong) NSURL *fakeURL;
@end

@implementation KataFakeReminder
- (NSString *)calendarItemIdentifier { return self.fakeIdentifier; }
- (EKCalendar *)calendar { return self.fakeCalendar; }
- (NSString *)title { return self.fakeTitle; }
- (NSString *)notes { return self.fakeNotes; }
- (BOOL)isCompleted { return self.fakeCompleted; }
- (void)setCompleted:(BOOL)value { self.fakeCompleted = value; }
- (NSUInteger)priority { return self.fakePriority; }
- (NSDateComponents *)dueDateComponents { return self.fakeDueDateComponents; }
- (NSDateComponents *)startDateComponents { return self.fakeStartDateComponents; }
- (NSArray *)recurrenceRules { return self.fakeRecurrenceRules; }
- (NSDate *)creationDate { return self.fakeCreationDate; }
- (NSDate *)lastModifiedDate { return self.fakeLastModifiedDate; }
- (NSURL *)URL { return self.fakeURL; }
@end

@interface KataFakeStore : EKEventStore
@property(nonatomic, strong) EKCalendar *fakeCalendar;
@property(nonatomic, strong) EKReminder *fakeReminder;
@property(nonatomic) NSUInteger saveCount;
@property(nonatomic, strong) EKReminder *savedReminder;
@property(nonatomic) BOOL completedAtSave;
@property(nonatomic) BOOL committedAtSave;
@end

@implementation KataFakeStore
- (NSArray<EKCalendar *> *)calendarsForEntityType:(EKEntityType)entityType {
    return self.fakeCalendar == nil ? @[] : @[self.fakeCalendar];
}
- (NSPredicate *)predicateForRemindersInCalendars:(NSArray<EKCalendar *> *)calendars {
    return [NSPredicate predicateWithValue:YES];
}
- (id)fetchRemindersMatchingPredicate:(NSPredicate *)predicate completion:(void (^)(NSArray<EKReminder *> *))completion {
    completion(self.fakeReminder == nil ? @[] : @[self.fakeReminder]);
    return nil;
}
- (EKCalendarItem *)calendarItemWithIdentifier:(NSString *)identifier {
    if ([self.fakeReminder.calendarItemIdentifier isEqualToString:identifier]) {
        return self.fakeReminder;
    }
    return nil;
}
- (BOOL)saveReminder:(EKReminder *)reminder commit:(BOOL)commit error:(NSError **)error {
    self.saveCount++;
    self.savedReminder = reminder;
    self.completedAtSave = reminder.isCompleted;
    self.committedAtSave = commit;
    return YES;
}
@end

#import "../eventkit_darwin.m"

static id KataDecode(void *value, size_t length) {
    if (value == NULL) {
        return nil;
    }
    NSData *data = [NSData dataWithBytes:value length:length];
    kata_reminders_eventkit_free(value);
    return [NSJSONSerialization JSONObjectWithData:data options:0 error:nil];
}

static NSDateComponents *KataDate(NSInteger year, NSInteger month, NSInteger day, NSInteger hour) {
    NSDateComponents *components = [[NSDateComponents alloc] init];
    components.year = year;
    components.month = month;
    components.day = day;
    if (hour != NSDateComponentUndefined) {
        components.hour = hour;
        components.minute = 30;
        components.timeZone = [NSTimeZone timeZoneForSecondsFromGMT:0];
    }
    return components;
}

int main(void) {
    @autoreleasepool {
        KataFakeCalendar *calendar = [KataFakeCalendar alloc];
        calendar.fakeIdentifier = @"fixture-list";
        calendar.fakeTitle = @"Fixture";
        calendar.fakeWritable = YES;

        KataFakeReminder *reminder = [KataFakeReminder alloc];
        reminder.fakeIdentifier = @"fixture-reminder";
        reminder.fakeCalendar = calendar;
        reminder.fakeTitle = @"Fixture task";
        reminder.fakeNotes = @"Fixture body";
        reminder.fakePriority = 5;
        reminder.fakeDueDateComponents = KataDate(2026, 12, 19, NSDateComponentUndefined);
        reminder.fakeStartDateComponents = KataDate(2026, 12, 19, 14);
        reminder.fakeRecurrenceRules = @[[[EKRecurrenceRule alloc] initRecurrenceWithFrequency:EKRecurrenceFrequencyWeekly interval:2 end:nil]];
        reminder.fakeCreationDate = [NSDate dateWithTimeIntervalSince1970:1766102400];
        reminder.fakeLastModifiedDate = [NSDate dateWithTimeIntervalSince1970:1766102460];

        KataFakeStore *store = [KataFakeStore alloc];
        store.fakeCalendar = calendar;
        store.fakeReminder = reminder;

        int error_code = KataRemindersOK;
        size_t length = 0;
        id snapshot = KataDecode(kata_snapshot(store, @"fixture-list", &length, &error_code), length);
        if (snapshot == nil || error_code != KataRemindersOK) {
            return 1;
        }
        error_code = KataRemindersOK;
        id get = KataDecode(kata_get(store, @"fixture-list", @"fixture-reminder", &length, &error_code), length);
        if (get == nil || error_code != KataRemindersOK) {
            return 2;
        }
        error_code = KataRemindersOK;
        void *blocked = kata_set_completed(store, @"fixture-list", @"fixture-reminder", YES, &length, &error_code);
        if (blocked != NULL || error_code != KataRemindersUnsupported || reminder.fakeCompleted || store.saveCount != 0) {
            return 5;
        }
        reminder.fakeRecurrenceRules = @[];
        error_code = KataRemindersOK;
        id set = KataDecode(kata_set_completed(store, @"fixture-list", @"fixture-reminder", YES, &length, &error_code), length);
        if (set == nil || error_code != KataRemindersOK) {
            return 3;
        }

        if (store.saveCount != 1 || store.savedReminder != reminder ||
            !store.completedAtSave || !store.committedAtSave) {
            return 6;
        }

        KataFakeCalendar *other = [KataFakeCalendar alloc];
        other.fakeIdentifier = @"other-list";
        other.fakeTitle = @"Other";
        other.fakeWritable = YES;
        KataFakeReminder *wrong_scope = [KataFakeReminder alloc];
        wrong_scope.fakeIdentifier = @"fixture-reminder";
        wrong_scope.fakeCalendar = other;
        wrong_scope.fakeTitle = @"Wrong scope";
        wrong_scope.fakeNotes = @"";
        wrong_scope.fakePriority = 0;
        wrong_scope.fakeRecurrenceRules = @[];
        KataFakeStore *negative_store = [KataFakeStore alloc];
        negative_store.fakeCalendar = calendar;
        negative_store.fakeReminder = wrong_scope;
        error_code = KataRemindersOK;
        id negative = KataDecode(kata_get(negative_store, @"fixture-list", @"fixture-reminder", &length, &error_code), length);
        if (negative != nil || error_code != KataRemindersReminderNotFound) {
            return 4;
        }

        NSDictionary *output = @{
            @"snapshot": snapshot,
            @"get": get,
            @"set": set,
            @"negative_code": @(error_code),
        };
        NSData *encoded = [NSJSONSerialization dataWithJSONObject:output options:0 error:nil];
        fwrite(encoded.bytes, 1, encoded.length, stdout);
        fputc('\n', stdout);
        return 0;
    }
}
