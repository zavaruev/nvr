#!/usr/bin/env node
/**
 * Снимки для документации по звуку и речи (docs/AUDIO.md).
 *
 * Отдельный скрипт, а не часть make-screenshots.js: у звука свой набор
 * страниц (журнал звуков, справочник голосов, сценарий по речи, поиск по
 * сказанному слову), и пересъёмка только их не трогает остальные сорок
 * снимков интерфейса.
 *
 * Запуск (нужен установленный playwright с chromium):
 *   NVR_USER=… NVR_PASSWORD=… node scripts/make-audio-screenshots.js
 *
 * NVR_URL — адрес WebUI (по умолчанию http://localhost:3001),
 * NVR_OUT — куда складывать (по умолчанию docs/screenshots),
 * NVR_ONLY — часть имени файла, чтобы переснять один снимок.
 */

const { chromium } = require('playwright')
const path = require('path')
const fs = require('fs')

const BASE = process.env.NVR_URL || 'http://localhost:3001'
const USER = process.env.NVR_USER || 'admin'
const PASSWORD = process.env.NVR_PASSWORD || ''
const OUT = process.env.NVR_OUT || path.join(__dirname, '..', 'docs', 'screenshots')

/** Фраза, по которой проверяется поиск в архиве. */
const SPEECH_WORD = process.env.NVR_SPEECH_WORD || 'кролик'

const SHOTS = [
  {
    file: '43-audio-events.png',
    title: 'Журнал звуков: речь, говорящий, плеер',
    viewport: { width: 1440, height: 900 },
    prepare: async (page) => {
      await page.goto(`${BASE}/audio-events`, { waitUntil: 'domcontentloaded' })
      await page.waitForTimeout(3500)
      // Режим «Речь»: на снимке должны быть фразы с расшифровкой и
      // говорящим, а не случайные «лай собаки».
      const speech = page.locator('button', { hasText: 'Речь' }).first()
      if (await speech.count()) {
        await speech.click()
        await page.waitForTimeout(2500)
      }
    },
  },
  {
    file: '44-voice-prints.png',
    title: 'Справочник голосов: кто сказал',
    viewport: { width: 1440, height: 900 },
    prepare: async (page) => {
      await page.goto(`${BASE}/recognition`, { waitUntil: 'domcontentloaded' })
      await page.waitForTimeout(2000)
      const voices = page.locator('button', { hasText: 'Голоса' }).first()
      if (await voices.count()) {
        await voices.click()
        await page.waitForTimeout(1800)
      }
    },
  },
  {
    file: '45-scenario-speech.png',
    title: 'Сценарий по речи: слова, голос, владелец и подтверждение лицом',
    viewport: { width: 1440, height: 1000 },
    prepare: async (page) => {
      await openSpeechScenario(page)
      // Условия сценария по речи: слова, свой/чужой голос, владелец,
      // подтверждение лицом. Прокручиваем так, чтобы над полем слов
      // остался выбор источника — видно, что сценарий именно «речь».
      const area = page.locator('textarea').first()
      await area.waitFor({ state: 'visible', timeout: 20000 })
      await page.waitForTimeout(800)
      await area.evaluate((el) => {
        const y = el.getBoundingClientRect().top + window.scrollY
        window.scrollTo(0, Math.max(0, y - 320))
      })
      await page.waitForTimeout(800)
    },
  },
  {
    file: '48-scenario-speech-notify.png',
    title: 'Сценарий по речи: уведомление со звуком фразы',
    viewport: { width: 1440, height: 1000 },
    prepare: async (page) => {
      await openSpeechScenario(page)
      const notify = page.locator('label', { hasText: 'Отправить уведомление' }).first()
      await notify.waitFor({ state: 'visible', timeout: 20000 })
      // Отмечаем уведомление, если сценарий его ещё не отправляет, и
      // выбираем вложение «Звук фразы» — на снимке должно быть видно,
      // что приходит в Telegram. Ничего не сохраняем.
      const checkbox = notify.locator('input[type="checkbox"]')
      if (!(await checkbox.isChecked())) await checkbox.check()
      await page.waitForTimeout(400)
      const telegram = page.locator('button', { hasText: 'Telegram' }).first()
      if (await telegram.count()) {
        const cls = (await telegram.getAttribute('class')) || ''
        if (!cls.includes('btn-primary')) await telegram.click()
      }
      const attach = page.locator('select').filter({ has: page.locator('option[value="audio"]') }).first()
      if (await attach.count()) {
        await attach.selectOption('audio')
        await page.waitForTimeout(400)
      }
      await attach.evaluate((el) => {
        const y = el.getBoundingClientRect().top + window.scrollY
        window.scrollTo(0, Math.max(0, y - 420))
      })
      await page.waitForTimeout(800)
    },
  },
  {
    file: '46-archive-search-speech.png',
    title: 'Поиск в архиве по сказанному слову',
    viewport: { width: 1440, height: 1000 },
    prepare: async (page) => {
      await page.goto(`${BASE}/recordings`, { waitUntil: 'domcontentloaded' })
      await page.waitForTimeout(2500)
      const mode = page
        .locator('select')
        .filter({ has: page.locator('option[value="semantic"]') })
        .first()
      if (await mode.count()) {
        await mode.selectOption('semantic')
        await page.waitForTimeout(800)
      }
      const input = page.locator('input[placeholder*="Опишите"]').first()
      if (await input.count()) {
        await input.fill(SPEECH_WORD)
        await input.press('Enter')
        await page.waitForTimeout(5000)
      }
    },
  },
  {
    file: '47-audio-notify-log.png',
    title: 'Журнал уведомлений: «Распознана речь»',
    viewport: { width: 1440, height: 900 },
    prepare: async (page) => {
      await page.goto(`${BASE}/notifications`, { waitUntil: 'domcontentloaded' })
      await page.waitForTimeout(3000)
      const log = page.locator('text=Журнал').first()
      if (await log.count()) {
        await log.scrollIntoViewIfNeeded()
        await page.waitForTimeout(800)
      }
    },
  },
]

/**
 * Открывает форму редактирования первого сценария с источником «Речь».
 * Страница тянет список с сервера, поэтому ждём карточку со словами:
 * иначе в кадр попадёт спиннер загрузки.
 */
async function openSpeechScenario(page) {
  await page.goto(`${BASE}/scenarios`, { waitUntil: 'domcontentloaded' })
  const card = page.locator('.card').filter({ hasText: 'Слова:' }).first()
  await card.waitFor({ state: 'visible', timeout: 20000 })
  await page.waitForTimeout(1000)
  await card.locator('button', { hasText: 'Изменить' }).first().click()
  await page.locator('textarea').first().waitFor({ state: 'visible', timeout: 20000 })
  await page.waitForTimeout(1000)
}

/** Прячет учётные данные в адресах потоков: снимки идут в документацию. */
async function maskCredentials(page) {
  await page.evaluate(() => {
    const mask = '•••••'
    const re = /(rtsp:\/\/[^:\s]+:)([^@\s]+)(@)/g
    for (const el of document.querySelectorAll('*')) {
      for (const node of el.childNodes) {
        if (node.nodeType !== Node.TEXT_NODE) continue
        if (node.textContent && re.test(node.textContent)) {
          node.textContent = node.textContent.replace(re, `$1${mask}$3`)
          re.lastIndex = 0
        }
      }
    }
  })
}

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
      await maskCredentials(page)
      await page.screenshot({ path: path.join(OUT, shot.file), type: 'png' })
      const size = fs.statSync(path.join(OUT, shot.file)).size
      done++
      console.log(`  OK   ${shot.file.padEnd(30)} ${Math.round(size / 1024)} KB — ${shot.title}`)
    } catch (e) {
      console.log(`  СБОЙ ${shot.file.padEnd(30)} ${String(e.message).slice(0, 90)}`)
    }
  }

  await browser.close()
  console.log(`\nСохранено снимков: ${done} из ${shots.length}`)
}

main().catch((e) => {
  console.error('Ошибка:', e.message)
  process.exit(1)
})
