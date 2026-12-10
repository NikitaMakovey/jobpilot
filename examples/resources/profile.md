<!--
  ПРИМЕР профиля кандидата. Все данные вымышлены (Alex Example).

  Зачем этот файл: матчер (оценка вакансий) и CV-редактор читают его для КАЖДОЙ вакансии.
  Здесь то, чего нет в master CV: где вы живёте, где можете работать, что ищете, что для вас
  неприемлемо и как должно выглядеть ваше резюме. Промпты в prompts/ общие для всех —
  всё личное живёт тут.

  Скопируйте в resources/private/profile.md (папка в .gitignore) и перепишите под себя.
  Пишите коротко, списками, на английском или русском — Claude поймёт оба. Любой раздел можно
  удалить: чего нет в профиле, матчер вынесет в «нюансы» как вопрос, а не как минус.
  HTML-комментарии вроде этого можно оставить или удалить.
-->

# Candidate profile

## Headline
<!-- Одна-две строки: кто вы. Подробности — в master_cv.md. -->

Senior Backend Engineer, 10+ years: Go and Kotlin services, APIs, high-throughput messaging.

## Location and time zone
<!-- Город, страна, UTC-смещение. От этого считается пересечение по часовым поясам. -->

- Based in Lisbon, Portugal. Time zone UTC+0 (UTC+1 in summer).

## Work authorization
<!-- Где вы можете легально работать и в каком формате (найм, B2B/контракт).
     Что требует визы/спонсорства. Это главный источник «дилбрейкеров». -->

- EU citizen: can work anywhere in the EU without a visa.
- Can work as an employee or as an independent contractor.
- No US work authorization; would need visa sponsorship.

## Work format and relocation
<!-- Удалёнка (какая: глобальная / только EU / с пересечением N часов), гибрид, офис —
     в каких городах. Готовы ли к релокации, куда, нужна ли поддержка. -->

- Prefers fully remote (EU or global with at least 4 hours of overlap with UTC+0).
- Hybrid or on-site only in Lisbon.
- Relocation: open to Spain or Ireland with relocation support.

## Languages
<!-- Языки и уровень. Матчер сверит с требованиями вакансии. -->

- English C1, Spanish B2, Portuguese native.

## Target roles and level
<!-- Какие роли и грейды ищете; какие роли подходят хуже (снижают оценку). -->

- Wants: Senior backend engineer (Go, or Kotlin/JVM), platform or payments teams,
  API-heavy products.
- Fit worse: frontend, mobile, data science, pure DevOps, management-only,
  junior or middle roles.

## Domains
<!-- Желательные и неприемлемые домены. -->

- Preferred: logistics, fintech, marketplaces.
- Not interested: gambling, crypto trading.

## Deal-breakers
<!-- Жёсткие ограничения. Матчер ставит дилбрейкер только если вакансия ЯВНО это требует. -->

- On-site only outside Lisbon without relocation support.
- Requires US citizenship or a security clearance.
- Gambling or crypto-trading companies.

## Score hints
<!-- Необязательно: как сдвигать оценку. Порог отправки в Telegram — MATCH_THRESHOLD в .env. -->

- 85+ only when Go or Kotlin is the main language and remote terms fit as-is.
- Salary below 55k EUR a year (if stated) is a con.

## CV rules
<!-- Как должно выглядеть резюме. Эти правила главнее стандартных правил стиля в
     prompts/cv_system.md, но не могут заставить выдумать факты. -->

- One page (the renderer always enforces this).
- Sections: Summary, Experience, Skills, Education. No Projects section.
- Contacts in the header: phone, email, LinkedIn. Never GitHub.
- Location line: "Lisbon, Portugal (UTC+0) · Remote"; hide it for US-only postings.
- Title line follows the vacancy title within Senior level; never claim Staff or Lead as held.
- Keep a spoken languages row in Skills when the vacancy asks for Spanish or Portuguese.
