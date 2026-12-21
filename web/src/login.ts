// Store edition: the fnOS app store does not allow a terminal to connect from
// the desktop login alone. Before the first shell the user enters their own
// account password; the broker verifies it and returns a token that every
// pane of this page then presents. The token lives only in this page's memory,
// so reloading or closing the page asks again. Neither the page nor the
// browser keeps the password.

export interface LoginGate {
  /** Resolves with a login token, asking for the password when there is none. */
  token(username: string): Promise<string>;
  /** Forgets a token the server no longer accepts, so the next call asks again. */
  invalidate(token: string): void;
}

interface LoginReply {
  token?: unknown;
  code?: unknown;
  message?: unknown;
}

export function createLoginGate(prefix: string): LoginGate {
  let current = '';
  let pending: Promise<string> | null = null;
  return {
    token(username) {
      if (current) return Promise.resolve(current);
      pending ??= askPassword(prefix, username).then((token) => {
        current = token;
        pending = null;
        return token;
      });
      return pending;
    },
    invalidate(token) {
      if (token === current) current = '';
    },
  };
}

function askPassword(prefix: string, username: string): Promise<string> {
  return new Promise((resolve) => {
    const previousFocus = document.activeElement;
    const overlay = document.createElement('div');
    overlay.className = 'login-overlay';
    // Deliberately not a login form: no <form>, no username field and no
    // autocomplete hints, so browsers do not offer to save or fill in the
    // password. The password is cleared from the field once it was sent.
    overlay.innerHTML = `
      <div class="login-card" role="dialog" aria-modal="true" aria-labelledby="login-title" aria-describedby="login-hint">
        <span class="empty-symbol" aria-hidden="true">&gt;_</span>
        <h2 id="login-title">登录终端</h2>
        <p id="login-hint" class="login-hint">请输入 <strong class="login-user"></strong> 的系统密码，验证通过后才会打开 Shell。</p>
        <label>密码<input name="fnterminal-secret" type="password" autocomplete="off" autocapitalize="off" spellcheck="false" maxlength="511" data-1p-ignore data-lpignore="true" data-bwignore /></label>
        <p class="login-error" role="alert" aria-live="assertive"></p>
        <button type="button" class="login-submit">登录</button>
      </div>`;
    const password = overlay.querySelector('input')!;
    const error = overlay.querySelector<HTMLElement>('.login-error')!;
    const submit = overlay.querySelector('button')!;
    overlay.querySelector('.login-user')!.textContent = username;
    document.body.append(overlay);
    password.focus();
    // Keyboard focus stays in the dialog: nothing behind it works before login.
    overlay.addEventListener('keydown', (event) => {
      if (event.key === 'Enter' && !event.isComposing && event.target === password) {
        event.preventDefault();
        send();
        return;
      }
      if (event.key !== 'Tab') return;
      const order = [password, submit];
      const at = order.findIndex((element) => element === document.activeElement);
      event.preventDefault();
      order[(at + (event.shiftKey ? order.length - 1 : 1)) % order.length].focus();
    });
    let busy = false;
    function send() {
      if (busy) return;
      if (!password.value) {
        error.textContent = '请输入密码。';
        password.focus();
        return;
      }
      busy = true;
      submit.disabled = true;
      submit.textContent = '正在验证…';
      error.textContent = '';
      const secret = password.value;
      password.value = '';
      void login(prefix, secret)
        .then((token) => {
          overlay.remove();
          if (previousFocus instanceof HTMLElement) previousFocus.focus();
          resolve(token);
        })
        .catch((e: unknown) => {
          error.textContent = e instanceof Error ? e.message : '登录失败，请重试。';
          password.focus();
        })
        .finally(() => {
          busy = false;
          submit.disabled = false;
          submit.textContent = '登录';
        });
    }
    submit.addEventListener('click', send);
  });
}

async function login(prefix: string, password: string): Promise<string> {
  let response: Response;
  try {
    response = await fetch(`${prefix}/api/login`, {
      method: 'POST',
      mode: 'same-origin',
      credentials: 'same-origin',
      redirect: 'error',
      cache: 'no-store',
      signal: AbortSignal.timeout(30000),
      headers: { 'Content-Type': 'application/json', 'X-Fnterminal-Request': '1' },
      body: JSON.stringify({ password }),
    });
  } catch {
    throw new Error('无法连接服务，请检查网络后重试。');
  }
  let reply: LoginReply = {};
  try {
    reply = (await response.json()) as LoginReply;
  } catch {
    // Plain-text errors (for example a rejected request) carry no JSON.
  }
  if (response.ok && typeof reply.token === 'string' && /^[A-Za-z0-9_-]{43}$/.test(reply.token))
    return reply.token;
  if (response.status === 401) throw new Error('密码错误，请重试。');
  if (response.status === 429) {
    const seconds = Number(response.headers.get('Retry-After'));
    const wait = Number.isFinite(seconds) && seconds > 0 ? Math.ceil(seconds / 60) : 5;
    throw new Error(`密码错误次数过多，请约 ${wait} 分钟后再试。`);
  }
  if (typeof reply.message === 'string' && reply.message) throw new Error(reply.message);
  throw new Error(`登录失败（HTTP ${response.status}），请稍后重试。`);
}
