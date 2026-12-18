// The startup script runs as the current user each time a terminal opens. It
// is stored on the NAS per account, so it follows the user across devices.
import type { LoginGate } from './login';

interface StartupReply {
  script: string;
  default: string;
  customized: boolean;
}

export interface SettingsDialog {
  readonly isOpen: boolean;
  open(): void;
}

export function createSettingsDialog(
  prefix: string,
  gate: LoginGate,
  notice: (message: string) => void,
  closed: () => void,
): SettingsDialog {
  let overlay: HTMLDivElement | undefined;
  let loading = false;
  const show = (settings: StartupReply) => {
    overlay = document.createElement('div');
    overlay.className = 'login-overlay';
    overlay.innerHTML = `
      <form class="login-card settings-card" role="dialog" aria-modal="true" aria-labelledby="settings-title" novalidate>
        <h2 id="settings-title">设置</h2>
        <label>启动脚本<textarea name="script" rows="16" spellcheck="false" autocapitalize="off" autocomplete="off" aria-describedby="settings-hint"></textarea></label>
        <p id="settings-hint" class="login-hint">每次打开终端、连接成功后，以你的账号用 Bash 执行，结束后进入 Shell。脚本在独立进程中运行，其中的 cd、export、alias 不会带入 Shell。清空并保存即可关闭。</p>
        <p class="login-error" role="alert"></p>
        <div class="settings-actions">
          <button type="button" name="reset">恢复默认</button>
          <button type="button" name="cancel">取消</button>
          <button type="submit">保存</button>
        </div>
      </form>`;
    const current = overlay;
    const form = overlay.querySelector('form')!;
    const script = form.querySelector('textarea')!;
    const error = form.querySelector<HTMLElement>('.login-error')!;
    const [reset, cancel, submit] = form.querySelectorAll('button');
    const close = () => {
      current.remove();
      overlay = undefined;
      closed();
    };
    script.value = settings.script;
    document.body.append(overlay);
    script.focus();
    script.setSelectionRange(0, 0);
    script.scrollTop = 0;
    reset.addEventListener('click', () => {
      script.value = settings.default;
      script.focus();
    });
    cancel.addEventListener('click', close);
    overlay.addEventListener('keydown', (event) => {
      if (event.isComposing) return;
      if (event.key === 'Escape') {
        event.preventDefault();
        // Escape must not throw away an edited script.
        if (script.value === settings.script) close();
        return;
      }
      if (event.key !== 'Tab') return;
      const order = [script, reset, cancel, submit];
      const at = order.findIndex((element) => element === document.activeElement);
      event.preventDefault();
      order[(at + (event.shiftKey ? order.length - 1 : 1)) % order.length].focus();
    });
    form.addEventListener('submit', (event) => {
      event.preventDefault();
      if (submit.disabled) return;
      submit.disabled = true;
      error.textContent = '';
      void startup(prefix, gate, script.value)
        .then(() => {
          close();
          notice('启动脚本已保存，新建终端或重新连接后生效。');
        })
        .catch((e: unknown) => {
          submit.disabled = false;
          error.textContent = e instanceof Error ? e.message : '保存失败，请重试。';
        });
    });
  };
  return {
    get isOpen() {
      return !!overlay;
    },
    open() {
      if (overlay || loading) return;
      loading = true;
      void startup(prefix, gate)
        .then(show)
        .catch((e: unknown) => notice(e instanceof Error ? e.message : '无法读取设置，请重试。'))
        .finally(() => {
          loading = false;
        });
    },
  };
}

/** Reads the startup script settings, saving script first when it is given. */
async function startup(prefix: string, gate: LoginGate, script?: string): Promise<StartupReply> {
  const request = async (path: string, init: RequestInit = {}) => {
    try {
      return await fetch(`${prefix}/api/${path}`, {
        credentials: 'same-origin',
        cache: 'no-store',
        signal: AbortSignal.timeout(10000),
        ...init,
      });
    } catch {
      throw new Error('无法连接服务，请检查网络后重试。');
    }
  };
  const account = await request('me');
  if (!account.ok) throw new Error('此账号暂时无法使用终端。');
  const me = (await account.json()) as {
    username: string;
    enabled: boolean;
    login_required?: boolean;
  };
  if (!me.enabled) throw new Error('终端尚未启用，请管理员在应用设置中启用。');
  for (let tries = 0; ; tries++) {
    const headers: Record<string, string> = {
      'Content-Type': 'application/json',
      'X-Fnterminal-Request': '1',
    };
    // Store edition: the same login that opens terminals protects this setting.
    const login = me.login_required ? await gate.token(me.username) : '';
    if (login) headers['X-Fnterminal-Login'] = login;
    const response = await request(
      'startup',
      script === undefined
        ? { headers }
        : { method: 'POST', mode: 'same-origin', headers, body: JSON.stringify({ script }) },
    );
    if (response.ok) return (await response.json()) as StartupReply;
    if (login && response.status === 401 && tries === 0) {
      gate.invalidate(login);
      continue;
    }
    const reply = (await response.json().catch(() => ({}))) as { message?: unknown };
    throw new Error(
      typeof reply.message === 'string' && reply.message
        ? reply.message
        : `设置请求失败（HTTP ${response.status}），请稍后重试。`,
    );
  }
}
