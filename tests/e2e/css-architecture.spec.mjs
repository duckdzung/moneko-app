import { test, expect } from '@playwright/test';

test('DUC-16: scoped category layout, focus, motion and short viewport overlay', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await page.clock.setFixedTime(new Date('2026-12-03T17:30:00Z'));
  await page.goto('/');
  await page.getByRole('button', { name: 'Cài đặt', exact: true }).filter({ visible: true }).click();
  await page.getByRole('button', { name: /^Danh mục Quản lý/ }).click();
  const region = page.locator('section[aria-label="Quản lý danh mục"]');
  await expect(region).toBeVisible();
  const food = region.getByRole('button', { name: 'Ăn uống 3 danh mục con' });
  for (const [width, height] of [[320,844],[390,844],[768,1024],[1024,768],[1440,900],[390,480]]) {
    await page.setViewportSize({ width, height });
    const layout = await region.evaluate(element => {
      const style = getComputedStyle(element);
      return { display: style.display, gap: style.rowGap, maxWidth: style.maxWidth, width: element.getBoundingClientRect().width, fits: document.documentElement.scrollWidth <= innerWidth };
    });
    expect(layout.display).toBe('grid');
    expect(layout.gap).toBe(width <= 767 ? '12px' : '16px');
    expect(layout.maxWidth).toBe('760px');
    expect(layout.width).toBeLessThanOrEqual(Math.min(width,760));
    expect(layout.fits).toBe(true);
    expect((await food.boundingBox()).height).toBeGreaterThanOrEqual(44);
    const bottom = page.locator('.mk-bottom');
    if (width < 1024) {
      await expect(bottom).toBeVisible();
      expect(await bottom.evaluate(e => getComputedStyle(e).position)).toBe('fixed');
      expect((await bottom.boundingBox()).height).toBeGreaterThanOrEqual(64);
    } else await expect(bottom).toBeHidden();
  }
  await page.keyboard.press('Tab');
  await food.focus();
  await expect(food).toBeFocused();
  expect(await food.evaluate(e => {
    const s = getComputedStyle(e);
    return { style: s.outlineStyle, width: s.outlineWidth, color: s.outlineColor, transition: s.transitionDuration };
  })).toEqual({ style: 'solid', width: '2px', color: 'rgb(128, 96, 75)', transition: '0s' });
  await page.getByRole('button', { name: 'Thêm giao dịch', exact: true }).filter({ visible: true }).click();
  const dialog = page.getByRole('dialog', { name: 'Thêm giao dịch' });
  await expect(dialog).toBeVisible();
  const bounds = await dialog.boundingBox();
  expect(bounds.width).toBeLessThanOrEqual(390);
  expect(bounds.height).toBeLessThanOrEqual(480);
  const amount = dialog.getByRole('textbox', { name: 'Số tiền' });
  const save = dialog.getByRole('button', { name: 'Lưu giao dịch', exact: true });
  const saveButton = await save.elementHandle();
  expect(await amount.evaluate((input, submit) => {
    for (let ancestor = input.parentElement; ancestor; ancestor = ancestor.parentElement) {
      if (ancestor.getAttribute('role') === 'dialog') return false;
      if (getComputedStyle(ancestor).overflowY === 'auto' && ancestor.scrollHeight > ancestor.clientHeight) {
        return !ancestor.contains(submit);
      }
    }
    return false;
  }, saveButton)).toBe(true);
  await expect(save).toBeInViewport({ ratio: 1 });
  expect(await amount.evaluate(e => parseFloat(getComputedStyle(e).fontSize))).toBeGreaterThanOrEqual(16);
  expect(await page.evaluate(() => Number(getComputedStyle(document.querySelector('.mk-overlay')).zIndex) > Number(getComputedStyle(document.querySelector('.mk-bottom')).zIndex))).toBe(true);
  await dialog.getByRole('button', { name: 'Đóng', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(region).toBeVisible();
});
