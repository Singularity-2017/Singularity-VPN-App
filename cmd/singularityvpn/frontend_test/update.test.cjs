const { test } = require('node:test');
const assert = require('node:assert/strict');
const { format_bytes, error_text, describe_view } = require('../frontend/update.js');

test('format_bytes formats bytes, kilobytes, and megabytes in Russian', () => {
  assert.equal(format_bytes(null), '');
  assert.equal(format_bytes(-1), '');
  assert.equal(format_bytes(512), '512 Б');
  assert.equal(format_bytes(2048), '2,0 КБ');
  assert.equal(format_bytes(14.2 * 1024 * 1024), '14,2 МБ');
});

test('error_text covers every known error code', () => {
  const codes = [
    'no_channels',
    'verify_failed',
    'download_failed',
    'apply_failed',
    'state_error',
    'check_failed',
    'update_disabled',
    'no_update'
  ];
  for (const code of codes) {
    const msg = error_text(code);
    assert.ok(msg && !msg.includes(code), `missing Russian message for ${code}: ${msg}`);
  }
  assert.match(error_text('custom_err'), /custom_err/);
});

test('describe_view returns quiet state when idle, disabled, or error', () => {
  assert.deepEqual(describe_view(null, ''), { row_badge: '', row_accent: false, show_dot: false, banner: null });
  assert.deepEqual(
    describe_view({ update: { enabled: false, phase: 'disabled' } }, ''),
    { row_badge: '', row_accent: false, show_dot: false, banner: null }
  );
  assert.deepEqual(
    describe_view({ update: { enabled: true, auto_update: true, phase: 'idle' } }, ''),
    { row_badge: '', row_accent: false, show_dot: false, banner: null }
  );
  assert.deepEqual(
    describe_view({ update: { enabled: true, auto_update: false, phase: 'idle' } }, ''),
    { row_badge: 'Выкл', row_accent: false, show_dot: false, banner: null }
  );
  assert.deepEqual(
    describe_view({ update: { enabled: true, auto_update: true, phase: 'error', last_error_code: 'check_failed' } }, ''),
    { row_badge: '', row_accent: false, show_dot: false, banner: null }
  );
});

test('describe_view shows checking and downloading progress badges without main banner', () => {
  assert.deepEqual(
    describe_view({ update: { enabled: true, auto_update: true, phase: 'checking' } }, ''),
    { row_badge: 'Проверка…', row_accent: false, show_dot: false, banner: null }
  );
  assert.deepEqual(
    describe_view({ update: { enabled: true, auto_update: true, phase: 'downloading', downloaded_bytes: 41, total_bytes: 100 } }, ''),
    { row_badge: '41%', row_accent: false, show_dot: false, banner: null }
  );
});

test('describe_view handles ready, dismissed, urgent, applying, and restart_needed', () => {
  const ready = describe_view({
    update: { enabled: true, auto_update: true, phase: 'ready', staged_version: 'v0.3.3' }
  }, '');
  assert.equal(ready.row_badge, '0.3.3');
  assert.equal(ready.row_accent, true);
  assert.equal(ready.show_dot, true);
  assert.equal(ready.banner.kind, 'ready');
  assert.equal(ready.banner.dismissible, true);
  assert.equal(ready.banner.action, 'Обновить сейчас');

  const dismissed = describe_view({
    update: { enabled: true, auto_update: true, phase: 'ready', staged_version: 'v0.3.3' }
  }, 'v0.3.3');
  assert.equal(dismissed.row_badge, '0.3.3');
  assert.equal(dismissed.show_dot, true);
  assert.equal(dismissed.banner, null);

  const urgent = describe_view({
    update: { enabled: true, auto_update: true, phase: 'ready', staged_version: 'v0.3.3', staged_urgent: true }
  }, 'v0.3.3');
  assert.equal(urgent.banner.kind, 'ready');
  assert.equal(urgent.banner.urgent, true);
  assert.equal(urgent.banner.dismissible, false);

  const applying = describe_view({
    update: { enabled: true, auto_update: true, phase: 'applying', staged_version: 'v0.3.3' }
  }, '');
  assert.equal(applying.row_badge, 'Установка…');
  assert.equal(applying.banner.kind, 'applying');

  const restart = describe_view({
    restart_needed: true,
    window_version: 'v0.3.2',
    update: { enabled: true, auto_update: true, phase: 'idle', current_version: 'v0.3.3' }
  }, '');
  assert.equal(restart.row_badge, 'Перезапуск');
  assert.equal(restart.show_dot, true);
  assert.equal(restart.banner.kind, 'restart');
  assert.equal(restart.banner.action, 'Перезапустить окно');
});
