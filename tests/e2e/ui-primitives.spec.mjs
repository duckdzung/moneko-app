import { test, expect } from '@playwright/test';
import { existsSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

test('DUC-17: development catalog uses native controls, loading, labels and responsive modal focus', async ({ page }) => {
  expect(existsSync(fileURLToPath(new URL('../../dist/src/shared/ui/catalog.html', import.meta.url)))).toBe(false);
  await page.goto('http://127.0.0.1:4174/src/shared/ui/catalog.html');
  await expect(page.getByRole('heading', { name: 'Moneko — UI catalog' })).toBeVisible();
  const loading = page.getByRole('button', { name: 'Đang lưu…' });
  await expect(loading).toBeDisabled();
  await expect(loading).toHaveAttribute('aria-busy', 'true');
  await expect(page.getByRole('button', { name: 'Xóa không khả dụng' })).toBeDisabled();
  await page.getByRole('button', { name: 'Nút chính' }).click();
  await expect(page.getByLabel('Số lần submit')).toHaveText('0');
  const input = page.getByRole('textbox', { name: 'Tên thử nghiệm' });
  await expect(input).toHaveAttribute('aria-invalid', 'true');
  await expect(page.getByRole('alert')).toHaveText('Nhập tên thử nghiệm.');
  await input.fill('Tên rất dài để kiểm tra trường nhập');
  await expect(input).toHaveAttribute('aria-invalid', 'false');
  await expect(page.getByRole('alert')).toHaveCount(0);
  await page.getByRole('textbox', { name: 'Ghi chú' }).fill('Nội dung mẫu');
  await page.getByRole('checkbox', { name: 'Số dư âm' }).check();
  await expect(page.getByRole('checkbox', { name: 'Số dư âm' })).toBeChecked();
  await page.getByRole('button', { name: 'Lưu mẫu' }).click();
  await expect(page.getByLabel('Số lần submit')).toHaveText('1');
  const icon = page.getByRole('button', { name: 'Nút biểu tượng' });
  expect((await icon.boundingBox()).width).toBeGreaterThanOrEqual(44);
  expect((await icon.boundingBox()).height).toBeGreaterThanOrEqual(44);
  const trigger = page.getByRole('button', { name: 'Mở dialog mẫu' });
  for (const [width,height] of [[1440,900],[390,480],[320,844]]) {
    await page.setViewportSize({width,height});
    await trigger.focus();
    await trigger.click();
    const dialog = page.getByRole('dialog', { name: 'Dialog mẫu' });
    const close = dialog.getByRole('button', { name: 'Đóng' });
    await expect(close).toBeFocused();
    await expect(dialog).toHaveAttribute('aria-modal', 'true');
    expect(await page.evaluate(() => document.body.style.overflow)).toBe('hidden');
    await page.keyboard.press('Shift+Tab');
    await expect(dialog.getByRole('button', { name: 'Hủy' })).toBeFocused();
    await page.keyboard.press('Tab');
    await expect(close).toBeFocused();
    const bounds=await dialog.boundingBox();
    expect(bounds.width).toBeLessThanOrEqual(Math.min(width,480));
    expect(bounds.height).toBeLessThanOrEqual(height);
    await page.keyboard.press('Escape');
    await expect(dialog).toHaveCount(0);
    await expect(trigger).toBeFocused();
    expect(await page.evaluate(() => document.body.style.overflow)).toBe('');
  }
});

for (const [width, height] of [[390, 480], [320, 844], [390, 844]]) {
  test(`Quick Add fields scroll without moving Save at ${width}×${height}`, async ({ page }) => {
    await page.setViewportSize({ width, height });
    await page.clock.setFixedTime(new Date('2026-12-03T17:30:00Z'));
    await page.goto('/');
    await page.getByRole('button', { name: 'Thêm giao dịch', exact: true }).filter({ visible: true }).click();
    const dialog = page.getByRole('dialog', { name: 'Thêm giao dịch' });
    const save = dialog.getByRole('button', { name: 'Lưu giao dịch', exact: true });
    await expect(save).toBeInViewport({ ratio: 1 });
    const savePosition = await save.boundingBox();

    for (const field of [
      dialog.getByRole('button', { name: /^Danh mục / }),
      dialog.getByRole('button', { name: 'Hôm nay', exact: true }),
      dialog.getByRole('textbox', { name: /Ghi chú/ }),
    ]) {
      for (let step = 0; step < 20; step++) {
        if (await field.evaluate(el => el === document.activeElement)) break;
        await page.keyboard.press('Tab');
      }
      await expect(field).toBeFocused();
      // Checking the hit target also catches an action bar painted over a field.
      await expect.poll(() => field.evaluate(el => {
        const { left, width, top, height } = el.getBoundingClientRect();
        return [0.2, 0.5, 0.8].every(fraction =>
          el.contains(document.elementFromPoint(left + width / 2, top + height * fraction)));
      })).toBe(true);
      await expect(save).toBeInViewport({ ratio: 1 });
      expect(await save.boundingBox()).toEqual(savePosition);
    }
  });
}

test('DUC-17: migrated transaction form keeps focus ownership, dirty guard and short sheet', async ({ page }) => {
  await page.clock.setFixedTime(new Date('2026-12-03T17:30:00Z'));
  await page.goto('/');
  for (const [width,height] of [[1440,900],[390,480]]) {
    await page.setViewportSize({width,height});
    const trigger = page.getByRole('button', { name: 'Thêm giao dịch', exact: true }).filter({ visible: true });
    await trigger.focus();
    await trigger.click();
    const dialog = page.getByRole('dialog', { name: 'Thêm giao dịch' });
    const close=dialog.getByRole('button', { name: 'Đóng', exact: true });
    const amount=dialog.getByRole('textbox', { name: 'Số tiền' });
    await expect(dialog).toBeVisible();
    if(width>=1024) await expect(amount).toBeFocused();
    else await expect(close).toBeFocused();
    expect(await page.evaluate(() => document.body.style.overflow)).toBe('hidden');
    await close.focus();
    await page.keyboard.press('Shift+Tab');
    await expect(dialog.getByRole('button', { name: 'Lưu giao dịch' })).toBeFocused();
    await page.keyboard.press('Tab');
    await expect(close).toBeFocused();
    await amount.fill('45000');
    page.once('dialog', native => native.dismiss());
    await close.click();
    await expect(dialog).toBeVisible();
    await expect(amount).toHaveValue('45.000');
    page.once('dialog', native => native.accept());
    await page.keyboard.press('Escape');
    await expect(dialog).toHaveCount(0);
    await expect(trigger).toBeFocused();
    expect(await page.evaluate(() => document.body.style.overflow)).toBe('');
  }
});
