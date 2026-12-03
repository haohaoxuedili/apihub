(function () {
  const $ = (s) => document.querySelector(s);
  const err = $('#err');
  const btn = $('#submitBtn');

  async function post(url, payload) {
    const res = await fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Apihub-CSRF': '1' },
      body: JSON.stringify(payload)
    });
    let data = {};
    try { data = await res.json(); } catch (e) {}
    if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
    return data;
  }

  const loginForm = $('#loginForm');
  if (loginForm) {
    loginForm.addEventListener('submit', async (e) => {
      e.preventDefault();
      err.textContent = '';
      btn.disabled = true;
      try {
        await post('/api/login', { password: $('#pwd').value });
        location.href = '/';
      } catch (ex) {
        err.textContent = ex.message;
        btn.disabled = false;
      }
    });
  }

  const setupForm = $('#setupForm');
  if (setupForm) {
    setupForm.addEventListener('submit', async (e) => {
      e.preventDefault();
      err.textContent = '';
      const pwd = $('#pwd').value, pwd2 = $('#pwd2').value;
      if (pwd.length < 8) { err.textContent = '密码至少 8 位'; return; }
      if (pwd !== pwd2) { err.textContent = '两次输入的密码不一致'; return; }
      btn.disabled = true;
      try {
        const data = await post('/api/setup', { password: pwd, site_name: $('#siteName').value });
        $('#keyOut').textContent = data.api_key || '';
        $('#done').style.display = 'block';
        btn.style.display = 'none';
        $('#pwd').closest('label').style.display = 'none';
        $('#pwd2').closest('label').style.display = 'none';
        $('#siteName').closest('label').style.display = 'none';
      } catch (ex) {
        err.textContent = ex.message;
        btn.disabled = false;
      }
    });
  }
})();
