(function (root) {
  'use strict';

  function format_bytes(n) {
    if (typeof n !== 'number' || !Number.isFinite(n) || n < 0) return '';
    if (n < 1024) return Math.round(n) + ' Б';
    if (n < 1024 * 1024) return (n / 1024).toFixed(1).replace('.', ',') + ' КБ';
    return (n / (1024 * 1024)).toFixed(1).replace('.', ',') + ' МБ';
  }

  function error_text(code) {
    const known = {
      no_channels: 'Нет доступных каналов обновления.',
      verify_failed: 'Проверка подписи или контрольной суммы не прошла.',
      download_failed: 'Не удалось скачать обновление. Попробуем позже.',
      apply_failed: 'Не удалось запустить установку обновления.',
      state_error: 'Не удалось прочитать или сохранить состояние обновлений.',
      check_failed: 'Не удалось проверить наличие обновлений.',
      update_disabled: 'Автообновление отключено в тестовой сборке.',
      no_update: 'Нет скачанного обновления, готового к установке.'
    };
    return known[code] || (code ? 'Ошибка обновления: ' + code : 'Не удалось проверить наличие обновлений.');
  }

  function bare_version(v) {
    return (v || '').replace(/^v/, '');
  }

  function describe_view(view, dismissed_version) {
    if (!view || !view.update) {
      return { row_badge: '', row_accent: false, show_dot: false, banner: null };
    }
    const u = view.update;
    const restart = !!view.restart_needed;
    const current = bare_version(u.current_version || view.window_version);
    const staged = bare_version(u.staged_version);

    if (restart) {
      return {
        row_badge: 'Перезапуск',
        row_accent: true,
        show_dot: true,
        banner: {
          kind: 'restart',
          urgent: false,
          title: current ? 'Обновление ' + current + ' установлено' : 'Обновление установлено',
          body: 'Перезапустите окно, чтобы перейти на новую версию.',
          action: 'Перезапустить окно',
          dismissible: false
        }
      };
    }

    if (u.phase === 'applying') {
      return {
        row_badge: 'Установка…',
        row_accent: true,
        show_dot: false,
        banner: {
          kind: 'applying',
          urgent: !!u.staged_urgent,
          title: staged ? 'Устанавливается обновление ' + staged + '…' : 'Устанавливается обновление…',
          body: 'Служба перезапустится на несколько секунд.',
          action: '',
          dismissible: false
        }
      };
    }

    if (u.phase === 'ready' && staged) {
      const show_banner = !!u.staged_urgent || dismissed_version !== u.staged_version;
      return {
        row_badge: staged,
        row_accent: true,
        show_dot: true,
        banner: show_banner ? {
          kind: 'ready',
          urgent: !!u.staged_urgent,
          title: (u.staged_urgent ? 'Важное обновление ' : 'Доступно обновление ') + staged,
          body: u.auto_update
            ? 'Установится само при отключении VPN или перезапуске службы.'
            : 'Скачано и проверено. Нажмите, чтобы установить сейчас.',
          action: 'Обновить сейчас',
          dismissible: !u.staged_urgent
        } : null
      };
    }

    if (u.phase === 'downloading') {
      const pct = u.total_bytes > 0 ? Math.min(100, Math.round(((u.downloaded_bytes || 0) * 100) / u.total_bytes)) : null;
      return {
        row_badge: pct !== null ? pct + '%' : 'Загрузка…',
        row_accent: false,
        show_dot: false,
        banner: null
      };
    }

    if (u.phase === 'checking') {
      return { row_badge: 'Проверка…', row_accent: false, show_dot: false, banner: null };
    }

    if (u.enabled && !u.auto_update) {
      return { row_badge: 'Выкл', row_accent: false, show_dot: false, banner: null };
    }

    return { row_badge: '', row_accent: false, show_dot: false, banner: null };
  }

  if (typeof module !== 'undefined') {
    module.exports = { format_bytes, error_text, describe_view };
  }
  if (!root.document) return;

  const $ = (id) => document.getElementById(id);
  const backend = () => root.go && root.go.main && root.go.main.App;

  let env = {
    ago: () => '',
    full_date: () => '',
    ask: async () => false,
    get_status: () => ({}),
    is_in_match: () => false,
    open_settings_update: () => {},
    on_change: () => {}
  };

  let data = null;
  let unsupported = false;
  let loading = false;
  let busy_action = false;
  let action_error = '';
  let applying_until = 0;
  let dismissed_version = '';
  try { dismissed_version = localStorage.getItem('update.dismissed') || ''; } catch (e) {}

  function init(options) {
    env = Object.assign(env, options || {});
    const dismiss = $('update-banner-dismiss');
    if (dismiss) {
      dismiss.addEventListener('click', () => {
        const ver = data && data.update && data.update.staged_version;
        if (!ver) return;
        dismissed_version = ver;
        try { localStorage.setItem('update.dismissed', ver); } catch (e) {}
        render();
        env.on_change();
      });
    }
    const banner_action = $('update-banner-action');
    if (banner_action) {
      banner_action.addEventListener('click', () => {
        const desc = describe_view(data, dismissed_version);
        if (!desc.banner) return;
        if (desc.banner.kind === 'restart') restart_now();
        else if (desc.banner.kind === 'ready') install_now();
      });
    }
  }

  function apply_response(answer) {
    if (!answer) return;
    if (answer.error) {
      if (answer.error.code === 'unknown_command') {
        unsupported = true;
      } else {
        action_error = error_text(answer.error.code);
      }
      render();
      return;
    }
    action_error = '';
    data = answer;
    const phase = answer.update && answer.update.phase;
    if (phase === 'applying') {
      applying_until = Math.max(applying_until, Date.now() + 180000);
    } else if (answer.restart_needed || phase === 'idle' || phase === 'error') {
      applying_until = 0;
    }
    render();
    env.on_change();
  }

  async function load() {
    if (unsupported || loading) return;
    const app = backend();
    if (!app || typeof app.Update_status !== 'function') return;
    loading = true;
    try {
      const answer = await app.Update_status();
      if (answer && answer.error && answer.error.code === 'unknown_command') {
        unsupported = true;
        render();
        return;
      }
      if (answer && !answer.error) {
        data = answer;
        const phase = answer.update && answer.update.phase;
        if (phase === 'applying') {
          applying_until = Math.max(applying_until, Date.now() + 180000);
        } else if (answer.restart_needed || phase === 'idle' || phase === 'error') {
          applying_until = 0;
        }
        render();
        env.on_change();
      }
    } catch (e) {
      // Ignore transient pipe drops while service restarts
    } finally {
      loading = false;
    }
  }

  async function check_now() {
    if (busy_action || unsupported) return;
    const app = backend();
    if (!app || typeof app.Check_update !== 'function') return;
    busy_action = true;
    action_error = '';
    render();
    try {
      const answer = await app.Check_update();
      apply_response(answer);
    } catch (e) {
      action_error = error_text('check_failed');
      render();
    } finally {
      busy_action = false;
      render();
    }
  }

  async function toggle_auto(enabled) {
    if (busy_action || unsupported) return;
    const app = backend();
    if (!app || typeof app.Set_auto_update !== 'function') return;
    busy_action = true;
    action_error = '';
    render();
    try {
      const answer = await app.Set_auto_update(enabled);
      apply_response(answer);
    } catch (e) {
      action_error = error_text('state_error');
      render();
    } finally {
      busy_action = false;
      render();
    }
  }

  async function install_now() {
    if (busy_action || unsupported) return;
    const app = backend();
    if (!app || typeof app.Apply_update !== 'function') return;
    const staged = bare_version(data && data.update && data.update.staged_version);
    const st = (env.get_status && env.get_status().state) || '';
    const busy_states = st === 'connected' || st === 'degraded' || st === 'connecting' || st === 'switching';
    if (env.is_in_match && env.is_in_match()) {
      const ok = await env.ask(
        'Идёт матч. Установить обновление' + (staged ? ' ' + staged : '') + ' сейчас? VPN отключится на несколько секунд, матч прервётся.',
        'Обновить'
      );
      if (!ok) return;
    } else if (busy_states) {
      const ok = await env.ask(
        'Установить обновление' + (staged ? ' ' + staged : '') + ' сейчас? VPN отключится на несколько секунд и подключится снова.',
        'Обновить'
      );
      if (!ok) return;
    }
    busy_action = true;
    action_error = '';
    applying_until = Date.now() + 180000;
    render();
    try {
      const answer = await app.Apply_update();
      if (answer && answer.error) applying_until = 0;
      apply_response(answer);
    } catch (e) {
      applying_until = 0;
      action_error = error_text('apply_failed');
      render();
    } finally {
      busy_action = false;
      render();
    }
  }

  async function restart_now() {
    if (busy_action) return;
    const app = backend();
    if (!app || typeof app.Restart_window !== 'function') return;
    busy_action = true;
    action_error = '';
    render();
    try {
      const outcome = await app.Restart_window();
      if (outcome && outcome.code) {
        action_error = 'Не удалось перезапустить окно: ' + (outcome.message || outcome.code);
        busy_action = false;
        render();
      }
    } catch (e) {
      action_error = 'Не удалось перезапустить окно.';
      busy_action = false;
      render();
    }
  }

  function make(tag, cls, text) {
    const el = document.createElement(tag);
    if (cls) el.className = cls;
    if (text !== undefined) el.textContent = text;
    return el;
  }

  function time_meta(prefix, iso) {
    if (!iso) return null;
    const p = make('div', 'update-meta');
    p.append(document.createTextNode(prefix + ' · '));
    const when = make('span', '', env.ago(iso));
    when.dataset.time = iso;
    when.dataset.tip = env.full_date(iso);
    p.append(when);
    return p;
  }

  function render_panel(box) {
    if (!box) return;
    box.textContent = '';

    const update_row = $('update-row');
    if (update_row) update_row.hidden = unsupported;
    if (unsupported) return;

    if (!data || !data.update) {
      box.append(make('div', 'muted', 'Загружаем сведения об обновлении…'));
      return;
    }

    const u = data.update;
    const ver = bare_version(u.current_version || data.window_version);
    if (ver) {
      const vrow = make('div', 'update-row');
      vrow.append(make('span', 'muted', 'Текущая версия'), make('span', 'num', ver));
      box.append(vrow);
    }

    if (!u.enabled || u.phase === 'disabled') {
      const note = make('div', 'muted update-status', 'Автообновление отключено в тестовой сборке.');
      note.dataset.tip = 'Обновляются только релизные сборки с номером версии вида X.Y.Z.';
      box.append(note);
      return;
    }

    const toggle_row = make('div', 'update-toggle-row');
    const label = make('span', 'update-toggle-label', 'Автообновление');
    label.dataset.tip = 'Скачивает и устанавливает новые версии, когда VPN отключён или при перезапуске службы. При выключении обновления проверяются и ставятся только вручную.';
    const sw = make('button', 'switch');
    sw.type = 'button';
    sw.id = 'auto-update-switch';
    sw.setAttribute('role', 'switch');
    sw.setAttribute('aria-checked', u.auto_update ? 'true' : 'false');
    sw.setAttribute('aria-label', 'Автообновление');
    sw.disabled = busy_action;
    sw.append(make('span', 'knob'), make('span', '', u.auto_update ? 'Вкл' : 'Выкл'));
    sw.addEventListener('click', () => toggle_auto(!u.auto_update));
    toggle_row.append(label, sw);
    box.append(toggle_row);

    const status_box = make('div', 'update-status');
    const staged = bare_version(u.staged_version);
    const latest = bare_version(u.latest_version);

    if (data.restart_needed) {
      const svc_ver = bare_version(u.current_version);
      status_box.append(make('div', 'update-status-title', svc_ver ? 'Обновление ' + svc_ver + ' установлено' : 'Обновление установлено'));
      status_box.append(make('div', 'muted', 'Перезапустите окно, чтобы перейти на новую версию.'));
    } else if (u.phase === 'checking') {
      status_box.append(make('div', '', 'Проверяем наличие обновлений…'));
    } else if (u.phase === 'downloading') {
      status_box.append(make('div', '', latest ? 'Скачиваем версию ' + latest + '…' : 'Скачиваем обновление…'));
      const bar = make('div', 'update-progress');
      const fill = make('div', 'update-progress-fill');
      const pct = u.total_bytes > 0 ? Math.min(100, Math.round(((u.downloaded_bytes || 0) * 100) / u.total_bytes)) : 0;
      fill.style.width = pct + '%';
      bar.append(fill);
      status_box.append(bar);
      if (u.total_bytes > 0) {
        const dl = format_bytes(u.downloaded_bytes || 0);
        const tot = format_bytes(u.total_bytes);
        status_box.append(make('div', 'muted num', dl + ' / ' + tot + ' · ' + pct + '%'));
      }
    } else if (u.phase === 'ready' && staged) {
      const head = make('div', 'update-ready-head');
      head.append(make('span', 'update-status-title', 'Доступна версия ' + staged));
      if (u.staged_urgent) head.append(make('span', 'update-urgent-badge', 'Срочное'));
      status_box.append(head);
      const size_str = u.staged_size > 0 ? 'Размер: ' + format_bytes(u.staged_size) + '. ' : '';
      const mode_str = u.auto_update
        ? 'Установится сама при отключении VPN или перезапуске службы.'
        : 'Готово к установке.';
      status_box.append(make('div', 'muted', size_str + mode_str));
    } else if (u.phase === 'applying') {
      status_box.append(make('div', 'update-status-title', staged ? 'Устанавливаем версию ' + staged + '…' : 'Устанавливаем обновление…'));
      status_box.append(make('div', 'muted', 'Служба перезапустится на несколько секунд.'));
    } else if (u.phase === 'error') {
      const err_el = make('div', 'update-error', error_text(u.last_error_code));
      if (u.last_error) err_el.dataset.tip = u.last_error;
      status_box.append(err_el);
    } else {
      status_box.append(make('div', 'muted', u.last_checked_at ? 'Установлена последняя версия' : 'Проверка ещё не выполнялась'));
    }

    if (u.last_checked_at) {
      const checked = time_meta('Проверено', u.last_checked_at);
      if (checked) status_box.append(checked);
    }

    if (u.failed_version) {
      const fver = bare_version(u.failed_version);
      const text = 'Версия ' + fver + ' не запустилась и была откачена';
      if (u.failed_at) {
        const meta = time_meta(text, u.failed_at);
        if (meta) {
          meta.classList.add('update-rollback');
          status_box.append(meta);
        }
      } else {
        status_box.append(make('div', 'update-meta update-rollback', text));
      }
    }

    box.append(status_box);

    if (action_error) {
      box.append(make('div', 'error', action_error));
    }

    const actions = make('div', 'update-actions');
    if (data.restart_needed) {
      const restart_btn = make('button', 'primary', 'Перезапустить окно');
      restart_btn.type = 'button';
      restart_btn.id = 'update-restart-button';
      restart_btn.disabled = busy_action;
      restart_btn.addEventListener('click', restart_now);
      actions.append(restart_btn);
    } else {
      if (u.phase === 'ready' && staged) {
        const install_btn = make('button', 'primary', 'Установить ' + staged);
        install_btn.type = 'button';
        install_btn.id = 'update-install-button';
        install_btn.disabled = busy_action;
        install_btn.addEventListener('click', install_now);
        actions.append(install_btn);
      }
      const check_btn = make('button', 'plain', 'Проверить обновления');
      check_btn.type = 'button';
      check_btn.id = 'update-check-button';
      const in_flight = u.phase === 'checking' || u.phase === 'downloading' || u.phase === 'applying';
      check_btn.disabled = busy_action || in_flight;
      check_btn.addEventListener('click', check_now);
      actions.append(check_btn);
    }
    box.append(actions);
  }

  function render() {
    const row_el = $('update-row');
    if (row_el) row_el.hidden = unsupported;
    const desc = describe_view(unsupported ? null : data, dismissed_version);

    const val = $('update-row-value');
    if (val) {
      val.textContent = desc.row_badge;
      val.classList.toggle('accent', !!desc.row_accent);
    }
    const dot = $('settings-update-dot');
    if (dot) dot.hidden = !desc.show_dot;

    const banner = $('update-banner');
    if (banner) {
      if (!desc.banner) {
        banner.hidden = true;
      } else {
        banner.hidden = false;
        banner.classList.toggle('urgent', !!desc.banner.urgent);
        const title = $('update-banner-title');
        if (title) title.textContent = desc.banner.title;
        const body = $('update-banner-body');
        if (body) {
          body.hidden = !desc.banner.body;
          body.textContent = desc.banner.body || '';
        }
        const dismiss = $('update-banner-dismiss');
        if (dismiss) dismiss.hidden = !desc.banner.dismissible;
        const actions = $('update-banner-actions');
        const action_btn = $('update-banner-action');
        if (actions && action_btn) {
          actions.hidden = !desc.banner.action;
          if (desc.banner.action) {
            action_btn.textContent = desc.banner.action;
            action_btn.disabled = busy_action;
          }
        }
      }
    }

    const panel = $('update-panel');
    if (panel && !panel.hidden) {
      render_panel($('update-body'));
    }
  }

  function is_applying() {
    const phase = data && data.update && data.update.phase;
    return phase === 'applying' || Date.now() < applying_until;
  }

  function applying_version() {
    const u = data && data.update;
    return bare_version((u && (u.staged_version || u.latest_version)) || '');
  }

  function open_panel() {
    if (env.open_settings_update) env.open_settings_update();
  }

  root.update_ui = {
    init,
    load,
    render,
    is_applying,
    applying_version,
    open_panel,
    format_bytes,
    error_text,
    describe_view
  };
})(typeof window !== 'undefined' ? window : globalThis);
