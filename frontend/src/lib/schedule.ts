// Interpret datetime-local input in the browser's timezone, rejecting impossible
// dates and spring-forward gaps instead of silently shifting the reservation.
export function scheduledLocalTime(value: string): Date {
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})$/.exec(value);
  if (!match) throw new Error('Enter a complete date and time.');
  const [, year, month, day, hour, minute] = match.map(Number);
  const date = new Date(year, month - 1, day, hour, minute);
  const sameLocal = (candidate: Date) => candidate.getFullYear() === year && candidate.getMonth() === month - 1 && candidate.getDate() === day && candidate.getHours() === hour && candidate.getMinutes() === minute;
  if (!sameLocal(date)) {
    throw new Error('This local time does not exist. Choose another date or time.');
  }
  // A backward offset transition lengthens the following local day. If adding
  // that extra interval reproduces the selected wall time, it occurs twice.
  const followingDay = new Date(year, month - 1, day + 1, hour, minute);
  const repeatedInterval = followingDay.getTime() - date.getTime() - 24 * 3600000;
  if (repeatedInterval > 0 && sameLocal(new Date(date.getTime() + repeatedInterval))) {
    throw new Error('This local time occurs twice during a clock change. Choose another time or use the CLI with an explicit UTC offset.');
  }
  return date;
}

export function scheduledWindow(start: string, end: string, now = Date.now()): {starts_at: string; ends_at: string} {
  const begins = scheduledLocalTime(start), finishes = scheduledLocalTime(end);
  if (begins.getTime() <= now) throw new Error('The start must be in the future.');
  if (finishes <= begins) throw new Error('The end must be after the start.');
  return {starts_at: begins.toISOString(), ends_at: finishes.toISOString()};
}

export function scheduledTime(value: string, timezone: string): string {
  return new Intl.DateTimeFormat(undefined, {dateStyle: 'medium', timeStyle: 'short', timeZone: timezone}).format(new Date(value));
}
