#!/usr/bin/env node
/**
 * Снимки для документации по скорости машин (docs/SPEED.md).
 *
 * Три кадра: разметка рубежей в настройках детекции, замер в журнале
 * событий и условие сценария по скорости. Отдельный скрипт, а не часть
 * make-screenshots.js: у скорости свои страницы, и пересъёмка только этих
 * трёх кадров не трогает остальные снимки интерфейса.
 *
 * Запуск (нужен playwright с chromium):
 *   NVR_URL=http://127.0.0.1:3001 NVR_USER=… NVR_PASSWORD=… \
 *     node scripts/make-speed-screenshots.js
 *
 * NVR_CAMERA — id камеры с настроенной калибровкой (обязателен для 49),
 * NVR_INTERVAL — часть имени файла, чтобы переснять один снимок,
 * NVR_OUT — куда складывать (по умолчанию docs/screenshots).
 */

const { chromium } = require('playwright')
const path = require('path')
const fs = require('fs')

const BASE = process.env.NVR_URL || 'http://localhost:3001'
const USER = process.env.NVR_USER || 'admin'
const PASSWORD = process.env.NVR_PASSWORD || ''
const OUT = process.env.NVR_OUT || path.join(__dirname, '..', 'docs', 'screenshots')
const CAMERA = process.env.NVR_CAMERA || ''
const RULE_NAME = process.env.NVR_RULE || 'тест скорость'

const SHOTS = [
  {
    file: '49-speed-settings.png',
    title: 'Настройка рубежей скорости в карточке камеры',
    viewport: { width: 1440, height: 1000 },
    prepare: async (page) => {
      if (!CAMERA) throw new Error('нужен NVR_CAMERA — id камеры с калибровкой')
      await page.goto(`${BASE}/cameras/${CAMERA}`, { waitUntil: 'domcontentloaded' })
      await page.waitForTimeout(2500)
      const tab = page.locator('button', { hasText: 'Детекция' }).first()
      await tab.click()
      // Панель детекции грузит настройки с сервера и картинку кадра —
      // ждём заголовок блока скорости, иначе в кадр попадёт спиннер.
      const title = page.locator('h4', { hasText: 'Скорость машин' }).first()
      await title.waitFor({ state: 'visible', timeout: 25000 })
      await page.waitForTimeout(2500)
      await title.evaluate((el) => {
        const y = el.getBoundingClientRect().top + window.scrollY
        window.scrollTo(0, Math.max(0, y - 120))
      })
      await page.waitForTimeout(1200)
    },
  },
  {
    file: '50-speed-events.png',
    title: 'Журнал событий: замер скорости и фильтр «Скорость»',
    viewport: { width: 1440, height: 900 },
    prepare: async (page) => {
      await page.goto(`${BASE}/events`, { waitUntil: 'domcontentloaded' })
      await page.waitForTimeout(2500)
      const kind = page.locator('select').filter({ has: page.locator('option[value="speed"]') }).first()
      await kind.waitFor({ state: 'visible', timeout: 15000 })
      await kind.selectOption('speed')
      await page.waitForTimeout(3000)
    },
  },
  {
    file: '51-speed-scenario.png',
    title: 'Сценарий по скорости: порог и подстановка {speed}',
    viewport: { width: 1440, height: 1000 },
    prepare: async (page) => {
      await page.goto(`${BASE}/scenarios`, { waitUntil: 'domcontentloaded' })
      const card = page.locator('.card').filter({ hasText: RULE_NAME }).first()
      await card.waitFor({ state: 'visible', timeout: 20000 })
      await page.waitForTimeout(800)
      await card.locator('button', { hasText: 'Изменить' }).first().click()
      // Ищем именно поле ввода в подписи: селектор по тексту на div ловит
      // родительский контейнер формы, и прокрутка уезжает в начало страницы.
      const field = page.locator('label', { hasText: 'Не медленнее' }).first()
      await field.waitFor({ state: 'visible', timeout: 20000 })
      await page.waitForTimeout(1200)
      await field.evaluate((el) => {
        const y = el.getBoundingClientRect().top + window.scrollY
        window.scrollTo(0, Math.max(0, y - 520))
      })
      await page.waitForTimeout(800)
    },
  },
]

async function main() {
  fs.mkdirSync(OUT, { recursive: true })

  const browser = await chromium.launch()
  const context = await browser.newContext({
    viewport: { width: 1440, height: 900 },
    deviceScaleFactor: 1,
    locale: 'ru-RU',
  })
  const page = await context.newPage()

  await page.goto(`${BASE}/login`, { waitUntil: 'domcontentloaded' })
  await page.waitForTimeout(1200)
  await page.locator('input').first().fill(USER)
  await page.locator('input[type="password"]').fill(PASSWORD)
  await page.locator('button:has-text("Войти")').click()
  await page.waitForTimeout(2500)

  const only = process.env.NVR_ONLY || ''
  const shots = only ? SHOTS.filter((s) => s.file.includes(only)) : SHOTS
  let done = 0

  for (const shot of shots) {
    try {
      await page.setViewportSize(shot.viewport || { width: 1440, height: 900 })
      await shot.prepare(page)
      await page.screenshot({ path: path.join(OUT, shot.file), type: 'png' })
      const size = fs.statSync(path.join(OUT, shot.file)).size
      done++
      console.log(`  OK   ${shot.file.padEnd(28)} ${Math.round(size / 1024)} KB — ${shot.title}`)
    } catch (e) {
      console.log(`  СБОЙ ${shot.file.padEnd(28)} ${String(e.message).slice(0, 120)}`)
    }
  }

  await browser.close()
  console.log(`\nСохранено снимков: ${done} из ${shots.length}`)
}

main().catch((e) => {
  console.error('Ошибка:', e.message)
  process.exit(1)
})
