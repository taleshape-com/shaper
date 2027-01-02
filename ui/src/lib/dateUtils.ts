// SPDX-License-Identifier: MPL-2.0

const MONTHS_SHORT = [
  "Jan",
  "Feb",
  "Mar",
  "Apr",
  "May",
  "Jun",
  "Jul",
  "Aug",
  "Sep",
  "Oct",
  "Nov",
  "Dec",
];

const MONTHS_FULL = [
  "January",
  "February",
  "March",
  "April",
  "May",
  "June",
  "July",
  "August",
  "September",
  "October",
  "November",
  "December",
];

const WEEKDAYS_SHORT = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];

const WEEKDAYS_FULL = [
  "Sunday",
  "Monday",
  "Tuesday",
  "Wednesday",
  "Thursday",
  "Friday",
  "Saturday",
];

const DATE_PATTERN_REGEX =
  /\[([^\]]*)\]|%%|%[YyBbmdAaeHIMSp]|YYYY|yyyy|YY|yy|MMMM|MMM|MM|M|dddd|ddd|DD|dd|D|HH|H|hh|h|mm|m|ss|s|SSS|A|a/g;

/**
 * Formats a Date object in UTC using a format pattern (Moment/Day.js tokens or strftime specifiers).
 * Uses fixed English month/weekday names so output is independent of browser/renderer locale.
 */
export function formatDatePattern(date: Date, pattern: string): string {
  const year = date.getUTCFullYear();
  const monthIdx = date.getUTCMonth();
  const month = monthIdx + 1;
  const day = date.getUTCDate();
  const weekdayIdx = date.getUTCDay();
  const hours24 = date.getUTCHours();
  const hours12 = hours24 % 12 || 12;
  const minutes = date.getUTCMinutes();
  const seconds = date.getUTCSeconds();
  const ms = date.getUTCMilliseconds();
  const isPM = hours24 >= 12;

  return pattern.replace(DATE_PATTERN_REGEX, (token, escaped) => {
    if (escaped !== undefined) return escaped;
    switch (token) {
      case "%%":
        return "%";
      case "YYYY":
      case "yyyy":
      case "%Y":
        return String(year).padStart(4, "0");
      case "YY":
      case "yy":
      case "%y":
        return String(Math.abs(year) % 100).padStart(2, "0");
      case "MMMM":
      case "%B":
        return MONTHS_FULL[monthIdx];
      case "MMM":
      case "%b":
        return MONTHS_SHORT[monthIdx];
      case "MM":
      case "%m":
        return String(month).padStart(2, "0");
      case "M":
        return String(month);
      case "dddd":
      case "%A":
        return WEEKDAYS_FULL[weekdayIdx];
      case "ddd":
      case "%a":
        return WEEKDAYS_SHORT[weekdayIdx];
      case "DD":
      case "dd":
      case "%d":
        return String(day).padStart(2, "0");
      case "D":
      case "%e":
        return String(day);
      case "HH":
      case "%H":
        return String(hours24).padStart(2, "0");
      case "H":
        return String(hours24);
      case "hh":
      case "%I":
        return String(hours12).padStart(2, "0");
      case "h":
        return String(hours12);
      case "mm":
      case "%M":
        return String(minutes).padStart(2, "0");
      case "m":
        return String(minutes);
      case "ss":
      case "%S":
        return String(seconds).padStart(2, "0");
      case "s":
        return String(seconds);
      case "SSS":
        return String(ms).padStart(3, "0");
      case "A":
      case "%p":
        return isPM ? "PM" : "AM";
      case "a":
        return isPM ? "pm" : "am";
      default:
        return token;
    }
  });
}

/**
 * Adds the specified number of years to a given date.
 */
export function addYears(date: Date, amount: number): Date {
  const newDate = new Date(date.getTime());
  newDate.setFullYear(newDate.getFullYear() + amount);
  return newDate;
}

/**
 * Checks if two dates are in the same month of the same year.
 */
export function isSameMonth(dateLeft: Date, dateRight: Date): boolean {
  return (
    dateLeft.getFullYear() === dateRight.getFullYear() &&
    dateLeft.getMonth() === dateRight.getMonth()
  );
}

/**
 * Formats a Date object into a string. Supports "MMM dd, yyyy" and "MMM, yyyy".
 */
export function formatDate(date: Date, formatStr: string): string {
  const day = String(date.getDate()).padStart(2, "0");
  const month = MONTHS_SHORT[date.getMonth()];
  const year = date.getFullYear();

  if (formatStr === "MMM dd, yyyy") {
    return `${month} ${day}, ${year}`;
  }
  if (formatStr === "MMM, yyyy") {
    return `${month}, ${year}`;
  }

  // Fallback token replacement if needed
  return formatStr
    .replace("MMM", month)
    .replace("dd", day)
    .replace("yyyy", String(year));
}
