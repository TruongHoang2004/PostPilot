const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const ts = require("typescript");
const source = fs.readFileSync(path.join(__dirname, "../src/lib/schedule.ts"), "utf8");
const moduleContext = { exports: {} };
vm.runInNewContext(ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2020 } }).outputText, moduleContext);
const { localDateKey, rangeBounds, selectSchedulePosts } = moduleContext.exports;
const post = (id, at, extra = {}) => ({id, channel_id: "a", content: "Táo đầu mùa", status: "SCHEDULED", scheduled_at: at, created_at: at, ...extra});
process.env.TZ = "Asia/Ho_Chi_Minh";
const posts = [
  post("before", "2026-10-25T16:59:59Z"),
  post("start", "2026-10-25T17:00:00Z"),
  post("end", "2026-11-01T16:59:59Z", {channel_id:"b", status:"FAILED"}),
  post("after", "2026-11-01T17:00:00Z"),
];
const filters = { date:"2026-10-28", range:"week", channel:"", status:"", query:"" };
assert.equal(selectSchedulePosts(posts, filters).map(p=>p.id).join(","), "start,end", "Monday-inclusive/Sunday-inclusive Vietnam week");
assert.equal(selectSchedulePosts(posts, {...filters, channel:"b", status:"FAILED", query:"TÁO"}).map(p=>p.id).join(","), "end", "combined filters");
assert.equal(selectSchedulePosts(posts, {...filters, status:"PUBLISHED"}).length, 0);
assert.equal(selectSchedulePosts(posts, {...filters, range:"all"}).length, 4);
assert.equal(selectSchedulePosts([post("published", "2026-10-20T00:00:00Z", {status:"PUBLISHED", published_at:"2026-10-28T01:00:00Z"})], {...filters, range:"day"}).length, 1, "published display uses actual publication date");
assert.equal(localDateKey(rangeBounds("2026-11-01", "week").start), "2026-10-26", "Sunday belongs to preceding Monday");
process.env.TZ = "America/New_York";
const dst = rangeBounds("2026-11-01", "day");
assert.equal((dst.end-dst.start)/3600000, 25, "calendar day spans DST fall-back");
assert.equal(selectSchedulePosts([post("late", "2026-11-02T04:59:59Z"), post("next", "2026-11-02T05:00:00Z")], {...filters, date:"2026-11-01", range:"day"}).map(p=>p.id).join(","), "late");
console.log("PASS: Vietnam week/day boundaries, combined filters, publication dates and DST calendar day");

// --- picker, calendar grid and suggestion helpers -------------------------------------------
process.env.TZ = "Asia/Ho_Chi_Minh";
const { toLocalInputValue, fromLocalInputValue, weekDays, groupPostsByDay, suggestSlots, hasConflict, combineDateAndTime } = moduleContext.exports;
assert.equal(toLocalInputValue(new Date(2026, 10, 10, 9, 5)), "2026-11-10T09:05");
assert.equal(fromLocalInputValue("2026-11-10T09:05").getTime(), new Date(2026, 10, 10, 9, 5).getTime());
assert.equal(fromLocalInputValue("garbage"), null);
assert.equal(weekDays("2026-11-12").join(","), "2026-11-09,2026-11-10,2026-11-11,2026-11-12,2026-11-13,2026-11-14,2026-11-15", "Monday-first week");
assert.equal(combineDateAndTime("2026-11-10", "19:30").getHours(), 19);
const grouped = groupPostsByDay([post("late", "2026-11-10T13:00:00Z"), post("early", "2026-11-10T01:00:00Z"), post("next", "2026-11-11T01:00:00Z")]);
assert.deepEqual([...grouped.keys()], ["2026-11-10", "2026-11-11"]);
assert.equal(grouped.get("2026-11-10").map(p => p.id).join(","), "early,late", "day groups sorted by time");
const now = new Date(2026, 10, 10, 10, 0); // Tue 10:00 local
const taken = [post("busy", new Date(2026, 10, 10, 19, 30).toISOString()), post("done", new Date(2026, 10, 11, 9, 0).toISOString(), { status: "PUBLISHED" }), post("other", new Date(2026, 10, 10, 12, 0).toISOString(), { channel_id: "b" })];
const suggestions = suggestSlots(taken, ["a"], ["09:00", "12:00", "19:30"], now, 3, 30);
assert.equal(suggestions.map(d => toLocalInputValue(d)).join(","), "2026-11-10T12:00,2026-11-11T09:00,2026-11-11T12:00", "skips past 09:00, the busy 19:30 on channel a, ignores published and other-channel posts");
assert.equal(suggestSlots(taken, ["a", "b"], ["12:00"], now, 1, 30)[0].getDate(), 11, "conflict on any selected channel is avoided");
assert.ok(hasConflict(taken, ["a"], new Date(2026, 10, 10, 19, 45), 30), "19:45 is within 30 minutes of the busy post");
assert.equal(hasConflict(taken, ["a"], new Date(2026, 10, 10, 20, 0), 30), null, "exactly 30 minutes apart is allowed");
console.log("PASS: picker values, week days, day grouping and free-slot suggestions");

// --- remediation helpers ---------------------------------------------------------------------
const { toggleWeekday, describeNote, validateMedia } = moduleContext.exports;
// vm-realm arrays have a foreign prototype, so compare joined values.
assert.equal(toggleWeekday([], 0).join(","), "1,2,3,4,5,6", "removing a day from 'every day' expands the set");
assert.equal(toggleWeekday([1, 2, 3, 4, 5, 6], 0).join(","), "", "re-adding the last day collapses back to 'every day'");
assert.equal(toggleWeekday([1, 3], 3).join(","), "1");
assert.equal(describeNote("CONFLICTS_SKIPPED", 2), "Đã bỏ qua 2 khung giờ trùng lịch trước bài này.");
assert.equal(describeNote("UNKNOWN", 0, "server text"), "server text", "unknown codes fall back to the server text");
assert.equal(validateMedia("IMAGE", [], "x"), "Định dạng IMAGE cần ít nhất một tệp.");
assert.equal(validateMedia("NONE", [], "  "), "Bài viết cần nội dung hoặc tệp đính kèm.");
assert.equal(validateMedia("NONE", [], "ok"), null);
const scheduledGroups = groupPostsByDay([post("pub", "2026-11-08T16:59:00Z", { status: "PUBLISHED", published_at: "2026-11-08T17:05:00Z" })], true);
assert.deepEqual([...scheduledGroups.keys()], ["2026-11-08"], "calendar cells group by scheduled_at (23:59 local on the 8th), not by the later publication instant");
console.log("PASS: weekday toggle, note codes, media rules and scheduled-day grouping");

// --- month calendar and click-to-schedule helpers --------------------------------------------
process.env.TZ = "Asia/Ho_Chi_Minh";
const { monthGrid, sameMonth, shiftMonth, isPastDay, defaultSlotForDay, statusTone, willDeleteAfterPublish } = moduleContext.exports;
{
  const grid = monthGrid("2026-11-15");
  assert.equal(grid.length, 42, "the month board always shows six weeks");
  assert.equal(grid[0], "2026-10-26", "Nov 1 2026 is a Sunday, so the Monday-first board starts on Oct 26");
  assert.equal(grid[41], "2026-12-06");
  assert.equal(grid.filter(day => sameMonth(day, "2026-11-15")).length, 30, "every day of November is on the board exactly once");
  assert.equal(monthGrid("2026-02-10")[0], "2026-01-26", "Feb 1 2026 is a Sunday as well");
  assert.equal(monthGrid("2026-12-31")[0], "2026-11-30", "year-end anchor still starts on the Monday before Dec 1");
  const { start, end } = rangeBounds("2026-11-15", "month");
  assert.equal(localDateKey(start), "2026-10-26");
  assert.equal(localDateKey(end), "2026-12-07", "range end is exclusive: the day after the last board cell");
  assert.equal(shiftMonth("2026-11-15", 1), "2026-12-01");
  assert.equal(shiftMonth("2026-01-31", -1), "2025-12-01", "month navigation never overflows into a 31st that does not exist");
  assert.equal(shiftMonth("2026-03-31", 1), "2026-04-01");
}
{
  const now = new Date(2026, 10, 10, 10, 0); // Tue 10 Nov 2026 10:00
  assert.equal(isPastDay("2026-11-09", now), true);
  assert.equal(isPastDay("2026-11-10", now), false, "today can still receive a schedule");
  const slots = ["09:00", "12:00", "19:30"];
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-11-12", slots, now, [], [], 30)), "2026-11-12T09:00", "future day starts at the first slot");
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-11-10", slots, now, [], [], 30)), "2026-11-10T12:00", "today skips slots that already passed");
  const busy = [post("busy", new Date(2026, 10, 10, 12, 0).toISOString(), { channel_id: "a" })];
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-11-10", slots, now, busy, ["a"], 30)), "2026-11-10T19:30", "a conflicting slot on the chosen channel is skipped");
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-11-10", slots, now, busy, ["b"], 30)), "2026-11-10T12:00", "another channel is unaffected");
  const late = new Date(2026, 10, 10, 21, 15);
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-11-10", slots, late, [], [], 30)), "2026-11-10T22:00", "after the last slot, fall back to the next full hour");
  const nearMidnight = new Date(2026, 10, 10, 23, 30);
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-11-10", slots, nearMidnight, [], [], 30)), "2026-11-10T23:35", "late evening must stay on the clicked day instead of rolling to 00:00");
  const lastMinutes = new Date(2026, 10, 10, 23, 58);
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-11-10", slots, lastMinutes, [], [], 30)), "2026-11-11T09:00", "when no time is left today the first slot of the next day is used");
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-11-11", [], now, [], [], 30)), "2026-11-11T09:00", "empty preferences fall back to the default slots");
}
assert.equal(statusTone("PUBLISHED"), "success");
assert.equal(statusTone("SCHEDULED"), "info");
assert.equal(statusTone("AWAITING_PLATFORM"), "info");
assert.equal(moduleContext.exports.isActiveStatus("AWAITING_PLATFORM"), true, "the platform still works on it");
assert.equal(willDeleteAfterPublish({ status: "AWAITING_PLATFORM", library_item_id: "i", delete_after_publish: true }), true);
assert.equal(statusTone("PENDING_APPROVAL"), "warning");
assert.equal(statusTone("FAILED"), "danger");
assert.equal(statusTone("CANCELLED"), "neutral");
assert.equal(willDeleteAfterPublish({ status: "SCHEDULED", library_item_id: "i", delete_after_publish: true }), true);
assert.equal(willDeleteAfterPublish({ status: "FAILED", library_item_id: "i", delete_after_publish: true }), true, "a retryable failure can still publish");
assert.equal(willDeleteAfterPublish({ status: "PUBLISHED", library_item_id: "i", delete_after_publish: true }), false, "already published: nothing left to promise");
assert.equal(willDeleteAfterPublish({ status: "CANCELLED", library_item_id: "i", delete_after_publish: true }), false);
assert.equal(willDeleteAfterPublish({ status: "SCHEDULED", library_item_id: "", delete_after_publish: true }), false, "item deleted: the flag is orphaned");
assert.equal(willDeleteAfterPublish({ status: "SCHEDULED", library_item_id: "i", delete_after_publish: false }), false);
const { isEditable, isCancellable, canUnschedule, postStateLabel, postTone } = moduleContext.exports;
const states = ["DRAFT", "PENDING_APPROVAL", "SCHEDULED", "QUEUED", "PROCESSING", "AWAITING_PLATFORM", "PUBLISHED", "FAILED", "REJECTED", "CANCELLED"];
const allowed = (rule, publication_unconfirmed) => states.filter(status => rule({ status, publication_unconfirmed })).join(",");
assert.equal(allowed(isEditable), "DRAFT,PENDING_APPROVAL,SCHEDULED,FAILED");
assert.equal(allowed(isCancellable), "DRAFT,PENDING_APPROVAL,SCHEDULED,QUEUED,FAILED,REJECTED");
assert.equal(allowed(canUnschedule), allowed(isCancellable));
assert.equal(allowed(isEditable, true), "", "a post that may be public is not edited or moved");
assert.equal(allowed(canUnschedule, true), "", "nor made a draft again");
assert.equal(allowed(isCancellable, true), allowed(isCancellable), "but it can be cancelled");
assert.equal(postStateLabel({ status: "FAILED" }), "Đăng thất bại");
assert.equal(postStateLabel({ status: "AWAITING_PLATFORM" }), "Nền tảng đang xử lý");
assert.equal(postStateLabel({ status: "FAILED", publication_unconfirmed: true }), "Chưa rõ đã đăng hay chưa");
assert.equal(postTone({ status: "FAILED" }), "danger");
assert.equal(postTone({ status: "FAILED", publication_unconfirmed: true }), "warning");
{
  // What the studio shows and offers for every state the API can report. "+" marks a button that sends the post again
  // although it may be public, "?" one that only goes through the queue.
  const { cancelNote, clickResult, isWaiting, lastError, nextTryText, postStateLine, resendQuestion, sendActions, showsError } = moduleContext.exports;
  const waits = { waiting_until: "2026-12-26T08:01:00Z" }, open = { publication_unconfirmed: true };
  const buttons = state => sendActions(state).map(a => `${a.label}${a.resend ? "+" : ""}${a.sync ? "" : "?"}`).join(" | ");
  for (const [state, label, tone, edit, cancel, send] of [
    [{ status: "DRAFT" }, "Bản nháp", "neutral", true, true, ""],
    [{ status: "PENDING_APPROVAL" }, "Chờ duyệt", "warning", true, true, ""],
    [{ status: "SCHEDULED" }, "Đã lên lịch", "info", true, true, "Đưa vào hàng đợi? | Đăng ngay"],
    [{ status: "QUEUED" }, "Trong hàng đợi", "info", false, true, ""],
    [{ status: "QUEUED", ...open }, "Chưa rõ đã đăng hay chưa", "warning", false, true, ""],
    [{ status: "QUEUED", ...open, publication_state: "NOT_CONFIRMED" }, "Chưa rõ đã đăng hay chưa", "warning", false, true, ""],
    [{ status: "PROCESSING", publication_state: "NOT_CONFIRMED" }, "Đang đăng", "info", false, false, ""],
    [{ status: "PROCESSING" }, "Đang đăng", "info", false, false, ""],
    [{ status: "AWAITING_PLATFORM" }, "Nền tảng đang xử lý", "info", false, false, ""],
    [{ status: "AWAITING_PLATFORM", platform: "YOUTUBE" }, "Nền tảng đang xử lý", "info", false, false, ""],
    [{ status: "AWAITING_PLATFORM", platform: "TIKTOK" }, "Nền tảng đang xử lý", "info", false, true, ""],
    [{ status: "AWAITING_PLATFORM", platform: "TIKTOK", platform_options: { TIKTOK: { mode: "inbox" } }, publication_state: "HANDED_OVER" }, "Đã gửi sang TikTok", "info", false, true, ""],
    [{ status: "AWAITING_PLATFORM", platform: "TIKTOK", platform_options: { TIKTOK: { mode: "direct" } } }, "Nền tảng đang xử lý", "info", false, false, ""],
    [{ status: "FAILED", platform: "TIKTOK", ...open, publication_state: "NOT_POSTED" }, "Chưa đăng trong app TikTok", "warning", false, true, "Gửi lại+ | Kiểm tra lại"],
    [{ status: "QUEUED", platform: "TIKTOK", ...open, publication_state: "NOT_POSTED" }, "Chưa đăng trong app TikTok", "warning", false, true, ""],
    [{ status: "PROCESSING", platform: "TIKTOK", publication_state: "NOT_POSTED" }, "Đang đăng", "info", false, false, ""],
    [{ status: "PUBLISHED", platform: "TIKTOK" }, "Đã đăng", "success", false, false, ""],
    [{ status: "PUBLISHED" }, "Đã đăng", "success", false, false, ""],
    [{ status: "FAILED" }, "Đăng thất bại", "danger", true, true, "Thử lại qua hàng đợi? | Thử lại ngay"],
    [{ status: "FAILED", ...waits }, "Tạm hoãn", "info", true, true, "Thử lại qua hàng đợi? | Thử lại ngay"],
    [{ status: "FAILED", ...waits, ...open }, "Tạm hoãn", "info", false, true, "Thử lại qua hàng đợi? | Thử lại ngay"],
    [{ status: "FAILED", ...open }, "Chưa rõ đã đăng hay chưa", "warning", false, true, "Đăng lại qua hàng đợi+? | Đăng lại+"],
    [{ status: "FAILED", ...open, publication_state: "NOT_CONFIRMED" }, "Chưa rõ đã đăng hay chưa", "warning", false, true, "Đăng lại+ | Kiểm tra lại"],
    [{ status: "REJECTED" }, "Bị từ chối", "danger", false, true, ""],
    [{ status: "CANCELLED" }, "Đã hủy", "neutral", false, false, ""],
  ]) {
    const name = JSON.stringify(state);
    assert.equal(postStateLabel(state), label, name);
    assert.equal(postTone(state), tone, name);
    assert.equal(isEditable(state), edit, `${name} can be edited`);
    assert.equal(isCancellable(state), cancel, `${name} can be cancelled`);
    assert.equal(canUnschedule(state), cancel && !state.publication_unconfirmed && state.status !== "AWAITING_PLATFORM", `${name} can be a draft again`);
    assert.equal(buttons(state), send, name);
    for (const action of sendActions(state)) {
      if (action.label === "Kiểm tra lại") assert.equal(action.question, undefined, "nothing is sent, so nothing is asked");
      else assert.equal(action.question, action.resend ? "resend" : state.status === "FAILED" ? "retry" : "publish", `${name} asks before “${action.label}”`);
    }
  }
  assert.equal(postStateLine({ status: "FAILED", ...waits }), "Tạm hoãn · Thử lại lúc 15:01, 26/12");
  assert.equal(postStateLine({ status: "FAILED" }), "Đăng thất bại");
  const shown = (status, last_error_code, last_error_message = "x") => showsError({ status, last_error_code, last_error_message });
  assert.ok(shown("FAILED", 0) && shown("FAILED", 429) && shown("QUEUED", 0) && shown("QUEUED", 32), "an attempt that went wrong");
  assert.ok(!shown("QUEUED", 429) && !shown("PROCESSING", 429) && !shown("SCHEDULED", 0, ""), "a limit the post has only waited for");
  assert.equal(nextTryText({ status: "FAILED", ...waits }), "Thử lại lúc 15:01, 26/12");
  assert.equal(nextTryText({ status: "FAILED" }), "");
  assert.equal(isWaiting({ status: "FAILED" }), false);
  const kept = { ...open, publication_state: "NOT_CONFIRMED" };
  assert.equal(clickResult({ status: "FAILED", ...kept }, "YouTube", false), "YouTube vẫn chưa xác nhận.", "it was asked again");
  assert.equal(clickResult({ status: "FAILED", ...kept }, "YouTube", true), "Chưa đăng lại được.", "had YouTube been asked, another publication would have begun");
  for (const state of [{ status: "QUEUED", ...kept }, { status: "AWAITING_PLATFORM" }, { status: "PUBLISHED" }, { status: "FAILED" }, { status: "FAILED", ...open }]) {
    assert.equal(clickResult(state, "YouTube", true) + clickResult(state, "YouTube", false), "", `${JSON.stringify(state)} says it itself`);
  }
  const error = (last_error_message, publication_state) => lastError({ status: "FAILED", last_error_message, publication_state }, "YouTube");
  assert.equal(error("refused (7)"), "refused (7)");
  assert.equal(error("outcome unknown: connection reset"), "outcome unknown: connection reset");
  assert.equal(error("outcome unknown: not confirmed within 24 hours", "NOT_CONFIRMED"), "YouTube chưa xác nhận sau 24 giờ.");
  for (const state of ["NOT_POSTED", undefined]) assert.equal(error("outcome unknown: not confirmed: the owner of the account has not posted it within 24 hours", state), "Video nằm trong hộp thư TikTok hơn 24 giờ.", "also once it is cancelled");
  assert.equal(showsError({ status: "AWAITING_PLATFORM", last_error_message: "handed over", publication_state: "HANDED_OVER" }), false, "it is the owner's turn, which is no error");
  const note = (state, verb = "hủy") => cancelNote(state, "TikTok", verb);
  assert.equal(note({ status: "SCHEDULED" }), "");
  assert.equal(note({ status: "FAILED" }), "");
  assert.equal(note({ status: "FAILED", ...open }), "Bài có thể đã lên TikTok, hủy ở đây không gỡ bài đó.");
  assert.equal(note({ status: "FAILED", ...open, publication_state: "NOT_CONFIRMED" }, "xoá"), "Bài có thể đã lên TikTok, xoá ở đây không gỡ bài đó.");
  assert.equal(note({ status: "FAILED", ...open, publication_state: "NOT_POSTED" }), "Video vẫn nằm trong hộp thư TikTok.");
  assert.equal(note({ status: "AWAITING_PLATFORM", publication_state: "HANDED_OVER" }), "Video vẫn nằm trong hộp thư TikTok.");
  assert.equal(note({ status: "AWAITING_PLATFORM" }), "Video vẫn có thể vào hộp thư TikTok.");
  assert.equal(resendQuestion({ status: "FAILED", publication_state: "NOT_POSTED" }, "TikTok").message, "Video có thể đã được đăng trong app TikTok. Gửi lại?");
  assert.equal(resendQuestion({ status: "FAILED", publication_state: "NOT_CONFIRMED" }, "TikTok").message, "Bài có thể đã lên TikTok. Đăng lại?");
  const inInbox = { status: "FAILED", publication_state: "NOT_POSTED" };
  assert.equal(clickResult(inInbox, "TikTok", false), "TikTok vẫn chưa xác nhận.", "still in the inbox, or no answer at all");
  assert.equal(clickResult(inInbox, "TikTok", true), "Chưa gửi lại được.");
  assert.equal(clickResult({ status: "AWAITING_PLATFORM", publication_state: "HANDED_OVER" }, "TikTok", true), "", "it says so itself");
  assert.equal(error("outcome unknown: not confirmed: YouTube không đọc được tệp này (videos.insert 400 invalidVideo)", "NOT_CONFIRMED"), "YouTube không đọc được tệp này (videos.insert 400 invalidVideo)");
  assert.equal(error("outcome unknown: not confirmed within 24 hours"), "YouTube chưa xác nhận sau 24 giờ.", "a cancelled post keeps the sentence without the state");
}
console.log("PASS: month board geometry, month navigation, past-day rule, default slot for a clicked day and status tones");

// The same month geometry must hold in a DST timezone (US fall-back 2026-11-01 and spring-forward 2026-03-08 inside the boards).
process.env.TZ = "America/New_York";
{
  const nov = monthGrid("2026-11-15");
  assert.equal(nov.length, 42);
  assert.equal(nov[0], "2026-10-26");
  assert.equal(new Set(nov).size, 42, "no duplicated or skipped day across the 25-hour fall-back day");
  assert.equal(nov[6], "2026-11-01", "the fall-back Sunday is the 7th cell");
  const mar = monthGrid("2026-03-10");
  assert.equal(new Set(mar).size, 42, "no duplicated or skipped day across the 23-hour spring-forward day");
  assert.ok(mar.includes("2026-03-08"));
  assert.equal(localDateKey(rangeBounds("2026-11-15", "month").end), "2026-12-07");
  assert.equal(shiftMonth("2026-03-31", 1), "2026-04-01");
  const nowNY = new Date(2026, 2, 7, 20, 0);
  assert.equal(toLocalInputValue(defaultSlotForDay("2026-03-08", ["09:00"], nowNY, [], [], 30)), "2026-03-08T09:00");
}
console.log("PASS: month geometry in a DST timezone");

{
  const { boardHours, boardTime } = moduleContext.exports;
  const now = new Date(2026, 11, 7, 10, 0);
  const slots = ["09:00", "12:00", "19:30"];
  const at = (day, hour, source) => { const d = boardTime(day, hour, source, slots, now, [], []); return d && toLocalInputValue(d); };
  assert.equal(at("2026-12-09", null, new Date(2026, 11, 8, 15, 45)), "2026-12-09T15:45", "month drop keeps the time of day");
  assert.equal(at("2026-12-09", 19, null), "2026-12-09T19:30", "an hour row uses the preferred minute");
  assert.equal(at("2026-12-09", 15, new Date(2026, 11, 8, 15, 45)), "2026-12-09T15:45", "same hour keeps the card's minute");
  assert.equal(at("2026-12-09", 14, null), "2026-12-09T14:00");
  assert.equal(at("2026-12-07", 9, null), null, "past cell is refused");
  assert.equal(at("2026-12-06", null, null), null, "past day is refused");
  assert.equal(boardHours([post("x", new Date(2026, 11, 7, 15, 5).toISOString())], slots).join(","), "9,12,15,19");
}
console.log("PASS: board drop times and hour rows");

{
  const store = new Map();
  const session = { getItem: key => store.get(key) ?? null, setItem: (key, value) => store.set(key, value), removeItem: key => store.delete(key) };
  const context = { exports: {}, sessionStorage: session };
  vm.runInNewContext(ts.transpileModule(fs.readFileSync(path.join(__dirname, "../src/lib/platforms.ts"), "utf8"), { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2020 } }).outputText, context);
  const { accessLeft, channelLabel, checkResult, connectResult, freshFile, hasStatistics, noteConnecting, platformName, publicLink, removeChannel, stays, stepFailed, takeConnecting } = context.exports;
  const plain = value => JSON.parse(JSON.stringify(value));

  assert.equal(platformName(undefined), "Facebook", "an older API does not name the platform");
  assert.equal(platformName("YOUTUBE"), "YouTube");
  assert.equal(platformName("SOMETHING"), "SOMETHING");
  assert.ok(hasStatistics("FACEBOOK") && hasStatistics(undefined) && !hasStatistics("YOUTUBE") && !hasStatistics("TIKTOK"));

  assert.equal(publicLink("FACEBOOK", "123_456"), "https://facebook.com/123_456");
  assert.equal(publicLink(undefined, "123_456"), "https://facebook.com/123_456");
  assert.equal(publicLink("YOUTUBE", "dQw4w9WgXcQ"), "https://www.youtube.com/watch?v=dQw4w9WgXcQ");
  assert.equal(publicLink("YOUTUBE", "a&b=c"), "https://www.youtube.com/watch?v=a%26b%3Dc");
  assert.equal(publicLink("TIKTOK", "7"), "");
  assert.equal(publicLink("YOUTUBE", ""), "");
  assert.equal(publicLink("FACEBOOK", undefined), "");

  assert.equal(freshFile("YOUTUBE", "https://media.example/a.mp4", "v1"), "https://media.example/a.mp4?x-visit=v1");
  assert.equal(freshFile("YOUTUBE", "https://media.example/a.mp4?w=1", "v1"), "https://media.example/a.mp4?w=1&x-visit=v1");
  for (const platform of ["FACEBOOK", undefined]) assert.equal(freshFile(platform, "https://other.example/a.jpg?Signature=1", "v1"), "https://other.example/a.jpg?Signature=1", "a signed address stays as it is");

  for (const [what, log, failed] of [
    ["Facebook published", { http_status: 200 }, false], ["YouTube wants the rest", { http_status: 308 }, false], ["YouTube has it", { http_status: 201, error_code: 0 }, false],
    ["TikTok refuses with HTTP 200", { http_status: 200, error_code: 403 }, true], ["Facebook is down", { http_status: 500 }, true], ["refused", { http_status: 400, error_code: 100 }, true], ["refused without a code", { http_status: 403 }, true], ["a bad request without a code", { http_status: 400 }, true],
    ["no answer", { http_status: 0 }, true],
  ]) assert.equal(stepFailed(log), failed, what);

  const back = (platform, query) => plain(connectResult(platform, new URLSearchParams(query)));
  assert.deepEqual(back("YOUTUBE", "oauth=success&count=1"), { done: "Đã kết nối YouTube." });
  assert.deepEqual(back("YOUTUBE", "oauth=error&message=Tài khoản Google này chưa có kênh YouTube."), { problem: { title: "Chưa kết nối được YouTube", message: "Tài khoản Google này chưa có kênh YouTube.", variant: "danger" } });
  assert.deepEqual(back("FACEBOOK", "oauth=success&count=3"), { done: "🎉 Đăng nhập Facebook thành công! Đã tự động kết nối và đồng bộ 3 Fanpage vào hệ thống." });
  assert.deepEqual(back("FACEBOOK", "oauth=success&count=1&skipped=Shop B"), { done: "🎉 Đăng nhập Facebook thành công! Đã tự động kết nối và đồng bộ 1 Fanpage vào hệ thống.",
    problem: { title: "Một số Fanpage chưa được kết nối", message: "Các Fanpage sau đã được liên kết với một workspace khác nên bị bỏ qua: Shop B", variant: "warning" } });
  assert.deepEqual(back("FACEBOOK", "oauth=error"), { problem: { title: "Đăng nhập Facebook thất bại", message: "Không thể xác thực Facebook", variant: "danger" } });
  assert.deepEqual(back("YOUTUBE", "oauth=error"), { problem: { title: "Chưa kết nối được YouTube", message: "Thử lại.", variant: "danger" } });
  assert.deepEqual(back("FACEBOOK", "oauth=success"), { done: "🎉 Đăng nhập Facebook thành công! Đã tự động kết nối và đồng bộ các Fanpage vào hệ thống." });
  assert.deepEqual(back(null, "oauth=success&count=1"), { done: "Đã kết nối." });
  assert.deepEqual(back(null, "oauth=error&message=x"), { problem: { title: "Chưa kết nối được", message: "x", variant: "danger" } });

  noteConnecting("YOUTUBE");
  assert.equal(takeConnecting(), "YOUTUBE");
  assert.equal(takeConnecting(), null, "the note is for one return only");
  store.set("postpilot_connecting", "<b>");
  assert.equal(takeConnecting(), null);
  context.sessionStorage = { getItem() { throw new Error("blocked"); }, setItem() { throw new Error("blocked"); } };
  noteConnecting("YOUTUBE");
  assert.equal(takeConnecting(), null, "a browser without storage");

  assert.equal(accessLeft("YOUTUBE"), "Đã xoá kênh, nhưng chưa thu hồi được quyền ở YouTube. Gỡ PostPilot trong tài khoản Google.");
  assert.equal(accessLeft("TIKTOK"), "Đã xoá kênh, nhưng chưa thu hồi được quyền ở TikTok. Gỡ PostPilot trong app TikTok.");
  assert.deepEqual(["YOUTUBE", "TIKTOK", "FACEBOOK", undefined].map(stays), [" Video đã đăng vẫn còn trên YouTube; muốn xoá thì vào YouTube Studio.", " Video đã gửi vẫn còn trên TikTok.", "", ""]);

  const checked = result => plain(checkResult({ channel_id: "c", ...result }));
  const gone = { tone: "danger", label: "Kết nối không còn dùng được" };
  assert.deepEqual(checked({ is_valid: true, token_status: "ACTIVE" }), { tone: "success", label: "Kết nối tốt" });
  assert.deepEqual(checked({ is_valid: false, token_status: "EXPIRED", error: "token invalid" }), gone, "the label says it already");
  assert.deepEqual(checked({ is_valid: false, token_status: "EXPIRED" }), gone, "the stored state, without a new check");
  assert.deepEqual(checked({ is_valid: false, token_status: "EXPIRED", error: "token invalid", account_changed: true }), { ...gone, detail: "Tài khoản đang dùng một kênh khác." });
  assert.deepEqual(checked({ is_valid: false, token_status: "ACTIVE", error: "token verification unavailable; check connection and retry" }), { tone: "warning", label: "Chưa kiểm tra được", detail: "Thử lại sau." }, "nothing is known, so nothing is said about the connection");
  assert.deepEqual(checked({ is_valid: false, token_status: "EXPIRED", error: "token verification unavailable; check connection and retry" }), { ...gone, detail: "Facebook không trả lời. Thử lại sau." }, "no English sentence of the API");
  assert.deepEqual(checked({ is_valid: true, token_status: "ACTIVE", last_checked_at: "2026-12-25T01:00:00Z" }), { tone: "success", label: "Kết nối tốt" }, "the stored state of an earlier check");

  const shop = { name: "Shop A", platform: "FACEBOOK" }, clips = { name: "Shop A", platform: "YOUTUBE" };
  assert.equal(channelLabel(shop, [shop, { platform: "FACEBOOK" }]), "Shop A", "one platform: the name alone");
  assert.deepEqual([shop, clips].map(c => channelLabel(c, [shop, clips])), ["Shop A · Facebook", "Shop A · YouTube"]);

  (async () => {
    const run = async (answers, yes) => {
      const calls = [];
      const result = await removeChannel(async abandon => { calls.push(abandon); const answer = answers.shift(); if (answer instanceof Error) throw answer; return answer; },
        async question => { calls.push(question); return yes; }).catch(error => error.message);
      return plain({ calls, result });
    };
    const busy = () => Object.assign(new Error("busy"), { openPosts: 2 }), question = "Kênh còn 2 bài đang đăng. Xoá luôn?";
    assert.deepEqual(await run([{ access_revoked: true }]), { calls: [false], result: { access_revoked: true } }, "nothing is on its way: no second question");
    assert.deepEqual(await run([busy(), { access_revoked: false }], true), { calls: [false, question, true], result: { access_revoked: false } });
    assert.deepEqual(await run([busy()], false), { calls: [false, question], result: null }, "the person keeps the channel");
    assert.deepEqual(await run([new Error("down")], true), { calls: [false], result: "down" }, "another refusal is no question");
  })().catch(error => { console.error(error); process.exitCode = 1; });
}
console.log("PASS: names, links, log lines and results of connecting for each platform");

{
  /** Runs a module of src/lib together with those it needs. */
  const load = name => {
    const context = { exports: {}, TextEncoder, require: id => load(path.basename(id)) };
    vm.runInNewContext(ts.transpileModule(fs.readFileSync(path.join(__dirname, `../src/lib/${name}.ts`), "utf8"), { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2020 } }).outputText, context);
    return context.exports;
  };
  const { optionLines, optionProblems, optionSections, optionsToSend, platformProblems, platformsOf, postName, readDraft, tidyOptions, withOptions, youtubePrivacies } = load("options");
  const plain = value => value === undefined ? undefined : JSON.parse(JSON.stringify(value));

  const page = { id: "page", platform: "FACEBOOK" }, tube = { id: "tube", platform: "YOUTUBE" }, second = { id: "second", platform: "YOUTUBE" };
  assert.deepEqual(plain(platformsOf(["tube", "page", "second"], [page, tube, second])), ["YOUTUBE", "FACEBOOK"], "each platform once");
  assert.deepEqual(plain(platformsOf(["tube"], [page], [{ id: "g", channels: [tube] }])), ["YOUTUBE"], "a channel known from its group only");
  assert.deepEqual(plain(platformsOf(["old"], [{ id: "old" }])), ["FACEBOOK"], "an older API does not name the platform");
  assert.deepEqual(plain(platformsOf([], [page])), []);

  assert.deepEqual(plain(optionSections(["FACEBOOK"], {})), []);
  assert.deepEqual(plain(optionSections(["FACEBOOK", "YOUTUBE"], {})), ["YOUTUBE"]);
  assert.deepEqual(plain(optionSections(["TIKTOK", "FACEBOOK"], {})), ["TIKTOK"], "nothing to choose, but the text goes nowhere");
  assert.deepEqual(plain(optionSections([], { YOUTUBE: { title: "a" } })), ["YOUTUBE"], "a draft without a channel shows the options it has");
  assert.deepEqual(plain(optionSections([], { YOUTUBE: {} })), ["YOUTUBE"], "the section stays while its last value is being replaced");

  const own = { title: "Mở hộp", privacy: "unlisted", made_for_kids: false };
  const stored = { YOUTUBE: own, TIKTOK: { mode: "inbox" } };
  assert.deepEqual(plain(withOptions({}, "YOUTUBE", { made_for_kids: false })), { YOUTUBE: { made_for_kids: false } }, "no is an answer");
  assert.deepEqual(plain(withOptions(stored, "YOUTUBE", { privacy: undefined, title: "" })), { YOUTUBE: { made_for_kids: false }, TIKTOK: { mode: "inbox" } });
  assert.deepEqual(plain(withOptions({ YOUTUBE: { playlist: "x" } }, "YOUTUBE", { title: "a" })), { YOUTUBE: { playlist: "x", title: "a" } }, "a field this studio does not know stays");

  assert.equal(optionsToSend(undefined, {}), undefined, "a post without options does not name them");
  assert.equal(optionsToSend(undefined, { YOUTUBE: {} }), undefined);
  assert.equal(optionsToSend({ YOUTUBE: {} }, {}), undefined);
  assert.equal(optionsToSend(stored, { TIKTOK: { mode: "inbox" }, YOUTUBE: { made_for_kids: false, privacy: "unlisted", title: "Mở hộp" } }), undefined, "the order of the fields does not matter");
  assert.equal(optionsToSend(stored, { ...stored, YOUTUBE: { ...own, title: " Mở \n hộp " } }), undefined, "the server would store the same title");
  assert.deepEqual(plain(optionsToSend(stored, { ...stored, YOUTUBE: { ...own, privacy: "public" } })), { YOUTUBE: { ...own, privacy: "public" }, TIKTOK: { mode: "inbox" } }, "all options are sent, also those that are not shown");
  assert.deepEqual(plain(optionsToSend({ YOUTUBE: own }, { YOUTUBE: {} })), {}, "none is a value of its own");
  assert.deepEqual(plain(optionsToSend(undefined, { YOUTUBE: { title: "  Mở   hộp " } })), { YOUTUBE: { title: "Mở hộp" } });
  assert.deepEqual(plain(tidyOptions(stored)), stored, "a library item gets what its form shows, although nothing in it has changed");
  assert.deepEqual(plain(tidyOptions({ YOUTUBE: { title: " Mở \u0007 hộp " } })), { YOUTUBE: { title: "Mở hộp" } });
  assert.deepEqual(plain(tidyOptions({ YOUTUBE: {} })), {}, "and none if it shows none");
  assert.deepEqual(plain(tidyOptions({ YOUTUBE: { title: "  " } })), {}, "blanks are no title");
  assert.deepEqual(plain(tidyOptions(undefined)), {});

  process.env.TZ = "Asia/Ho_Chi_Minh";
  const { changesFrom, changesLeft, endedBy, requestOf, saveResult } = load("edits");
  const link = [{ content: "Link", attachments: [] }], open = { YOUTUBE: { ...own, privacy: "public" } };
  const opened = { id: "p", status: "SCHEDULED", content: "Mô tả\n", media_type: "VIDEO", media_urls: ["a.mp4"], scheduled_at: "2027-02-03T03:00:00Z", platform_options: { YOUTUBE: own } };
  const shown = { content: " Mô tả\n", mediaType: "VIDEO", urls: ["a.mp4"], scheduledAt: "2027-02-03T10:00", options: { YOUTUBE: own }, comments: link };
  const changes = (form, post) => plain(changesFrom({ ...opened, ...post }, link, { ...shown, ...form }));
  assert.deepEqual(changes({}), {}, "what is shown as it is stored is not sent");
  assert.deepEqual(changes({ content: "Khác " }), { content: "Khác" });
  assert.deepEqual(changes({ content: "" }), { content: "" }, "a video may lose its text");
  assert.deepEqual(changes({ urls: ["b.mp4"] }), { media_type: "VIDEO", link_url: "", media_urls: ["b.mp4"] });
  assert.deepEqual(changes({ mediaType: "REEL" }), { media_type: "REEL", link_url: "", media_urls: ["a.mp4"] });
  assert.deepEqual(changes({ mediaType: "LINK", urls: ["https://a.example"] }), { media_type: "LINK", link_url: "https://a.example", media_urls: [] });
  assert.deepEqual(changes({ mediaType: "LINK", urls: ["https://a.example"] }, { media_type: "LINK", link_url: "https://a.example", media_urls: null }), {});
  assert.deepEqual(changes({ scheduledAt: "2027-02-05T10:00" }), { scheduled_at: "2027-02-05T03:00:00.000Z" });
  assert.deepEqual(changes({ scheduledAt: "" }), {}, "no time is not a time");
  assert.deepEqual(changes({ options: open }), { platform_options: open });
  for (const comments of [[], [{ content: "Khác", attachments: [] }]]) assert.deepEqual(changes({ comments }), { comments });
  assert.deepEqual(Object.keys(changesFrom(opened, link, { ...shown, comments: undefined })), [], "comments that could not be loaded stay as they are");

  // After a save that failed: now is the post as the server has it, touched what this person has changed so far.
  const left = (now, form, ...touched) => plain(changesLeft({ ...opened, ...now }, link, { ...shown, ...form }, Object.fromEntries(touched.map(field => [field, null]))));
  assert.deepEqual(left({ platform_options: open }, {}, "platform_options"), { platform_options: { YOUTUBE: own } }, "it had arrived, and was taken back in the form");
  assert.deepEqual(left({ platform_options: open }, { options: open }, "platform_options"), {}, "it had arrived");
  assert.deepEqual(left({}, { options: open }, "platform_options"), { platform_options: open }, "it had not");
  assert.deepEqual(left({ content: "Của đồng nghiệp", platform_options: open }, { scheduledAt: "2027-02-05T10:00" }, "scheduled_at"), { scheduled_at: "2027-02-05T03:00:00.000Z" }, "what somebody else has changed stays");
  assert.deepEqual(left({ content: "Của đồng nghiệp" }, { content: "Của mình" }, "content"), { content: "Của mình" }, "unless this person has changed it too");

  const request = (from, to, patch = {}) => requestOf({ status: from }, { status: to }, patch), text = { content: "Khác" };
  for (const now of ["REJECTED", "SCHEDULED", "CANCELLED", "PUBLISHED"]) for (const patch of [{}, text]) assert.equal(request("REJECTED", now, patch), "submit", "a rejected post is submitted; what no longer fits is refused by the server");
  assert.equal(request("REJECTED", "PENDING_APPROVAL"), "none", "the submission had arrived");
  assert.equal(request("REJECTED", "PENDING_APPROVAL", text), "update");
  for (const opened of ["SCHEDULED", "PENDING_APPROVAL", "FAILED"]) for (const now of [opened, "REJECTED", "CANCELLED"]) {
    assert.equal(request(opened, now, text), "update", "a save never submits a post, not even one that was rejected meanwhile");
    assert.equal(request(opened, now), "none", "the save had arrived");
  }

  const ended = (opened, now) => endedBy({ status: "SCHEDULED", ...opened }, now), before = "2027-01-01T03:00:00Z", refused = { status: "REJECTED", reviewed_at: "2027-01-02T03:00:00Z", rejection_note: "Sai giá" };
  for (const opened of [{}, { reviewed_at: before }, { status: "PENDING_APPROVAL" }, { status: "FAILED" }, { ...refused, reviewed_at: before, rejection_note: "Sai chữ" }]) {
    assert.equal(ended(opened, refused), "Bài bị từ chối: Sai giá", "who has the form open reads why, the second time as well");
    assert.equal(ended(opened, { ...refused, rejection_note: undefined }), "Bài bị từ chối");
  }
  assert.equal(ended(refused, refused), "", "it was opened to be corrected");
  for (const opened of [{}, refused, { status: "FAILED" }]) assert.equal(ended(opened, { ...refused, status: "CANCELLED" }), "Bài đã hủy");
  for (const status of ["SCHEDULED", "PENDING_APPROVAL", "FAILED", "PUBLISHED", "PROCESSING"]) assert.equal(ended({}, { ...refused, status }), "", "the request finds out");

  const told = (from, saved) => saveResult({ status: from }, saved), waits = { status: "FAILED", waiting_until: "2027-02-03T03:00:00Z" };
  assert.equal(told("REJECTED", { status: "PENDING_APPROVAL" }), "Đã gửi bài vào hộp phê duyệt.");
  assert.equal(told("SCHEDULED", { status: "PENDING_APPROVAL" }), "Đã lưu. Bài quay về chờ duyệt vì nội dung thay đổi.");
  assert.equal(told("PENDING_APPROVAL", { status: "PENDING_APPROVAL" }), "Đã lưu thay đổi.");
  assert.equal(told("SCHEDULED", { status: "SCHEDULED" }), "Đã lưu thay đổi.");
  assert.equal(told("FAILED", { status: "SCHEDULED" }), "Đã đổi lịch; bài sẽ được thử đăng lại vào giờ mới.");
  assert.equal(told("FAILED", { status: "FAILED" }), "Đã lưu. Bài vẫn ở trạng thái lỗi: đổi giờ hoặc bấm thử lại để đăng.");
  assert.equal(told("SCHEDULED", { status: "FAILED" }), "Đã lưu. Bài vẫn ở trạng thái lỗi: đổi giờ hoặc bấm thử lại để đăng.", "it was due before the second click");
  assert.equal(told("FAILED", waits), "Đã lưu thay đổi.", "PostPilot tries that one again by itself");
  assert.equal(told("SCHEDULED", { status: "FAILED", publication_unconfirmed: true }), "Đã lưu thay đổi.", "nobody is sent to publish a post that may be out");
  for (const status of ["PUBLISHED", "QUEUED", "PROCESSING", "AWAITING_PLATFORM"]) assert.equal(told("FAILED", { status }), "Đã lưu thay đổi.", "it was published meanwhile");

  const video = { content: "Xem ngay", media_type: "VIDEO", media_urls: ["a.mp4"], platform_options: { YOUTUBE: own } };
  const problems = (change, comments) => plain(platformProblems(["FACEBOOK", "YOUTUBE"], { ...video, ...change }, comments));
  const title = text => ({ platform_options: { YOUTUBE: { ...own, title: text } } });
  assert.deepEqual(problems({}), []);
  assert.deepEqual(problems({ content: "", media_type: "REEL" }), [], "a description may be empty");
  assert.deepEqual(plain(platformProblems(["FACEBOOK"], { content: "<", media_type: "NONE" })), [], "nothing changes for Facebook");
  assert.deepEqual(plain(platformProblems(["YOUTUBE"], { content: "Chào", media_type: "NONE" })), ["Chưa có tiêu đề YouTube", "Chưa chọn chế độ hiển thị YouTube", "Chưa chọn video có dành cho trẻ em không", "YouTube cần đúng một video"], "all at once");
  assert.deepEqual(problems(title("  ")), ["Chưa có tiêu đề YouTube"]);
  assert.deepEqual(problems(title("ộ".repeat(100))), []);
  assert.deepEqual(problems(title(`  ${"a".repeat(50)}   ${"b".repeat(49)} `)), [], "counted as it is stored");
  assert.deepEqual(problems(title("a".repeat(101))), ["Tiêu đề YouTube dài quá 100 ký tự"]);
  assert.deepEqual(problems(title("🎬".repeat(50))), []);
  assert.deepEqual(problems(title("🎬".repeat(51))), ["Tiêu đề YouTube dài quá 100 ký tự"], "an emoji counts twice, as on the server");
  for (const text of ["a > b", "a < b"]) assert.deepEqual(problems(title(text)), ["Tiêu đề YouTube có ký tự < hoặc >"]);
  assert.deepEqual(problems({ content: "ộ".repeat(1666) + "ab" }), [], "5000 bytes");
  assert.deepEqual(problems({ content: "ộ".repeat(1667) }), ["Phần mô tả YouTube dài quá 5000 byte"]);
  for (const text of ["<3", ">3"]) assert.deepEqual(problems({ content: text }), ["Phần mô tả YouTube có ký tự < hoặc >"]);
  assert.deepEqual(problems({ content: `\n ${"ộ".repeat(1666)}ab  \n` }), [], "measured as it is sent");
  assert.deepEqual(problems({ media_urls: ["a.mp4", "cover.jpg"] }), ["YouTube cần đúng một video"]);
  assert.deepEqual(problems({ media_type: "ALBUM" }), ["YouTube cần đúng một video"]);
  for (const picture of ["a.jpg", "a.JPEG", "a.png?v=1", "a.webp", "a.gif"]) assert.deepEqual(problems({ media_urls: [picture] }), ["YouTube cần đúng một video"], "a picture that was turned into a video post");
  assert.deepEqual(problems({ media_urls: ["https://now.example/a.gif.mov"] }), []);
  assert.deepEqual(problems({ media_urls: null }), ["YouTube cần đúng một video"]);
  assert.deepEqual(problems({ media_type: "LINK", media_urls: [] }), ["YouTube cần đúng một video", "YouTube không nhận link riêng, hãy để link trong nội dung"]);
  assert.deepEqual(problems({}, true), ["YouTube không nhận bình luận tự động"]);
  const onTikTok = (change, comments) => plain(platformProblems(["TIKTOK"], { content: "", media_type: "VIDEO", media_urls: ["a.mp4"], ...change }, comments));
  assert.deepEqual(onTikTok({}), [], "no options, no text");
  assert.deepEqual(onTikTok({ content: "<".repeat(9000), media_type: "REEL" }), [], "the text is not sent");
  for (const urls of [["a.mp4", "b.mp4"], ["a.png"], []]) assert.deepEqual(onTikTok({ media_urls: urls }), ["TikTok cần đúng một video"]);
  assert.deepEqual(onTikTok({ media_type: "LINK", media_urls: [] }, true), ["TikTok cần đúng một video", "TikTok không nhận link", "TikTok không nhận bình luận tự động"]);
  assert.deepEqual(plain(platformProblems(["TIKTOK", "YOUTUBE"], { content: "", media_type: "IMAGE", media_urls: ["a.jpg"], platform_options: { YOUTUBE: own } })), ["YouTube cần đúng một video", "TikTok cần đúng một video"], "each platform for itself");

  assert.deepEqual(plain(optionProblems({ YOUTUBE: { title: "a > b" + "c".repeat(100) } })), ["Tiêu đề YouTube dài quá 100 ký tự", "Tiêu đề YouTube có ký tự < hoặc >"], "not even a draft can have it");
  for (const unfinished of [undefined, {}, { YOUTUBE: {} }, { YOUTUBE: { title: "a".repeat(100) } }]) assert.deepEqual(plain(optionProblems(unfinished)), [], "a draft may be unfinished");

  const reads = [];
  const drafted = change => id => { reads.push(id); return Promise.resolve({ id, ...video, ...change }); };
  (async () => {
    assert.equal(await readDraft(["FACEBOOK"], "a", drafted({})), null);
    assert.deepEqual(reads, [], "nothing is read for Facebook");
    assert.deepEqual(plain(await readDraft(["FACEBOOK", "YOUTUBE"], "a", drafted({}))), { draft: { id: "a", ...video }, missing: [] });
    assert.deepEqual(plain((await readDraft(["YOUTUBE"], "a", drafted({ comments: [{ content: "Link" }] }))).missing), ["YouTube không nhận bình luận tự động"], "no list tells the comments");
    assert.deepEqual(plain((await readDraft(["YOUTUBE"], "a", drafted({ comments: [], platform_options: {} }))).missing), ["Chưa có tiêu đề YouTube", "Chưa chọn chế độ hiển thị YouTube", "Chưa chọn video có dành cho trẻ em không"]);
    assert.deepEqual(plain((await readDraft(["TIKTOK"], "a", drafted({ comments: [{ content: "Link" }] }))).missing), ["TikTok không nhận bình luận tự động"]);
    assert.deepEqual(reads, ["a", "a", "a", "a"]);
  })().catch(error => { console.error(error); process.exitCode = 1; });

  const lines = (platform, options) => optionLines(platform, options).map(line => `${line.label}: ${line.value}`);
  assert.deepEqual(plain(lines("YOUTUBE", stored)), ["Tiêu đề YouTube: Mở hộp", "Chế độ hiển thị: Ai có link", "Dành cho trẻ em: Không", "Có cảnh giống thật do AI tạo hoặc đã chỉnh sửa: Không"]);
  assert.deepEqual(plain(lines("YOUTUBE", { YOUTUBE: { privacy: "friends", made_for_kids: true, synthetic_media: true, tags: ["a"] } })), ["Tiêu đề YouTube: —", "Chế độ hiển thị: friends", "Dành cho trẻ em: Có", "Có cảnh giống thật do AI tạo hoặc đã chỉnh sửa: Có", "tags: [\"a\"]"], "what is missing or unknown is shown, not hidden");
  assert.deepEqual(plain(lines("YOUTUBE", undefined)), ["Tiêu đề YouTube: —", "Chế độ hiển thị: —", "Dành cho trẻ em: —", "Có cảnh giống thật do AI tạo hoặc đã chỉnh sửa: Không"], "no answer is not a no");
  assert.deepEqual(plain(youtubePrivacies), [{ value: "public", label: "Công khai" }, { value: "unlisted", label: "Ai có link" }, { value: "private", label: "Riêng tư" }], "the words of the form");
  for (const { value, label } of youtubePrivacies) assert.equal(lines("YOUTUBE", { YOUTUBE: { privacy: value } })[1], `Chế độ hiển thị: ${label}`, "and of the approver");
  assert.deepEqual(plain(lines("FACEBOOK", stored)), []);
  assert.deepEqual(plain(lines(undefined, undefined)), []);
  for (const options of [stored, {}, undefined]) assert.deepEqual(plain(lines("TIKTOK", options)), ["Cách đăng: Gửi vào hộp thư TikTok, mở thông báo trong app TikTok để đăng", "Nội dung: Không gửi sang TikTok"]);
  assert.deepEqual(plain(lines("TIKTOK", { TIKTOK: { mode: "inbox", privacy: "SELF_ONLY" } })), ["Cách đăng: Gửi vào hộp thư TikTok, mở thông báo trong app TikTok để đăng", "Nội dung: Không gửi sang TikTok", "privacy: SELF_ONLY"]);
  assert.deepEqual(plain(lines("TIKTOK", { TIKTOK: { mode: "direct", privacy: "SELF_ONLY" } })), ["mode: direct", "privacy: SELF_ONLY"], "nothing is said about a way this studio does not know");
  assert.deepEqual(plain(lines("LINKEDIN", { LINKEDIN: { title: "a", tags: [1] } })), ["title: a", "tags: [1]"]);

  assert.equal(postName({ title: " Tên ", content: "Nội dung", media_type: "NONE" }), "Tên");
  assert.equal(postName({ content: "Nội dung", media_type: "VIDEO", platform_options: { YOUTUBE: own } }), "Nội dung");
  assert.equal(postName({ content: "  ", media_type: "VIDEO", platform_options: { YOUTUBE: own } }), "Mở hộp", "a video without a text has the name people know");
  assert.equal(postName({ content: "", media_type: "VIDEO" }), "Video");
  assert.equal(postName({ content: "", media_type: "?" }), "Bài viết");
  assert.equal(selectSchedulePosts([post("tube", "2026-10-28T01:00:00Z", { content: "", platform_options: { YOUTUBE: own } })], { ...filters, range: "all", query: "MỞ HỘP" }).length, 1, "found by the name it is shown with");
}
console.log("PASS: options of a platform: what a form shows, checks and sends, and how a post is named");
