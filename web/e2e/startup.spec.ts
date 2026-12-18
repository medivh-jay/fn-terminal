import { test, expect } from '@playwright/test';

test('startup script shows system information, can be changed, turned off and reset', async ({
  page,
}) => {
  const rows = page.locator('.terminal-session:not([hidden]) .xterm-rows');
  const dialog = page.getByRole('dialog', { name: '设置' });
  const script = dialog.getByRole('textbox', { name: '启动脚本' });
  const connected = () => expect(page.locator('#connection-text')).toHaveText('已连接');
  const open = () => page.getByRole('button', { name: '设置', exact: true }).click();
  const save = async () => {
    await dialog.getByRole('button', { name: '保存' }).click();
    await expect(dialog).toBeHidden();
    await page.getByRole('button', { name: '重新连接', exact: true }).click();
    await connected();
  };
  await page.goto('/app/com-medivh-terminal/');
  await connected();
  for (const text of ['|_____|', 'IP 地址', 'CPU 占用', '内存占用', '启动时间'])
    await expect(rows).toContainText(text);
  await page.screenshot({ path: '../build/startup-desktop.png' });

  await open();
  await expect(script).toHaveValue(/LOGO/);
  await expect(script).toBeFocused();
  await page.screenshot({ path: '../build/startup-settings.png' });
  await script.fill('echo "it\'s $((40 + 2))"');
  await page.keyboard.press('Escape');
  await expect(dialog).toBeVisible();
  await save();
  await expect(rows).toContainText("it's 42");
  await expect(rows).not.toContainText('CPU 占用');

  // Stored on the server, so another page of the same user sees it too.
  await page.reload();
  await connected();
  await expect(rows).toContainText("it's 42");
  await open();
  await script.fill('x'.repeat(8 * 1024 + 1));
  await dialog.getByRole('button', { name: '保存' }).click();
  await expect(dialog.getByRole('alert')).toContainText('8 KB');
  await script.fill('');
  await save();
  await page.locator('.terminal-session:not([hidden]) .xterm-helper-textarea').focus();
  await page.keyboard.type("printf 'PLAIN_%s\\n' SHELL");
  await page.keyboard.press('Enter');
  await expect(rows).toContainText('PLAIN_SHELL');
  await expect(rows).not.toContainText("it's 42");

  await open();
  await dialog.getByRole('button', { name: '恢复默认' }).click();
  await save();
  await expect(rows).toContainText('CPU 占用');
});

test('settings fit a narrow screen', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 664 });
  await page.goto('/app/com-medivh-terminal/');
  await expect(page.locator('.xterm-rows')).toContainText('运行时长');
  await page.screenshot({ path: '../build/startup-mobile.png' });
  await page.getByRole('button', { name: '设置', exact: true }).click();
  await expect(page.getByRole('button', { name: '保存' })).toBeInViewport();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await page.screenshot({ path: '../build/startup-settings-mobile.png' });
});
