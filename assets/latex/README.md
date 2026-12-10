# assets/latex

Публичный LaTeX-шаблон, которым `cveditor` собирает PDF резюме (`LATEX_DIR`, по умолчанию
`assets/latex`). Личных данных здесь нет: содержимое резюме приходит из
`resources/private/master_cv.md` через Claude, а сюда кладётся только оформление.

| Файл | Что это | Лицензия |
| --- | --- | --- |
| `jobpilot-cv.cls` | Изменённая копия `awesome-cv.cls` из Awesome CV, автор Claud D. Park, https://github.com/posquit0/Awesome-CV, коммит `b7b6340`. Переименован, как рекомендует LPPL для изменённых файлов; список изменений — в шапке файла и в `THIRD_PARTY_NOTICES.md` | LaTeX Project Public License v1.3c, https://www.latex-project.org/lppl/ |
| `fonts/Roboto-*.ttf` | Roboto, Google, https://github.com/googlefonts/roboto | Apache License 2.0, см. `fonts/LICENSE` |

Иконки FontAwesome не нужны: рендерер (`internal/cvrender`) отключает их в шапке резюме,
а пакет `fontawesome` берётся из бандла tectonic.

Свой шаблон: скопируйте папку, поменяйте файлы и укажите путь в `LATEX_DIR`. Рендерер
ожидает `jobpilot-cv.cls` (`cvrender.ClassFile`, `\documentclass{jobpilot-cv}`) и папку `fonts/` с Roboto (см. `internal/cvrender/render.go`).
Если шаблон начинает использовать новые LaTeX-пакеты, добавьте их в
`deploy/latex-warmup/warmup.tex`, чтобы Docker-образ собирал PDF без сети.
