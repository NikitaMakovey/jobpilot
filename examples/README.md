# examples/

Вымышленные образцы личных файлов (кандидат «Alex Example», реальных данных нет).
Каждый, кто запускает свой экземпляр jobpilot, кладёт СВОИ версии в `resources/private/`
(папка в `.gitignore`, в git не попадает) — вручную или через `make setup`.

| Образец | Куда скопировать | Обязателен | Кто читает |
| --- | --- | --- | --- |
| `resources/master_cv.md` | `resources/private/master_cv.md` | да | матчер, CV-редактор: единственный источник фактов о вашем опыте |
| `resources/profile.md` | `resources/private/profile.md` | очень желательно | матчер, CV-редактор: локация, часовой пояс, право на работу, релокация, языки, целевые роли, дилбрейкеры, правила резюме |
| `resources/goals.md` | `resources/private/goals.md` | нет | матчер: зарплата, тип компании, сроки |
| `resources/reference/reference_cv_example.md` | `resources/private/reference/reference_cv_<что-угодно>.md` | нет | CV-редактор: пример стиля (тон, плотность, буллеты) |

Быстрый старт вручную:

    mkdir -p resources/private/reference
    cp examples/resources/master_cv.md examples/resources/profile.md resources/private/
    # отредактируйте оба файла под себя; goals.md и reference/ — по желанию

Заметки:
- Если в `resources/private/reference/` нет файлов `reference_cv*.md`, CV-редактор берёт
  вымышленный образец отсюда как пример стиля (только стиль, не факты).
- Поиск вакансий (`config/search.json`, тоже личный и в `.gitignore`) делается по шаблону
  `config/search.example.json`.
- LaTeX-шаблон и шрифты общие и лежат в `assets/latex/` — их копировать не нужно.
- HTML-комментарии (`<!-- ... -->`) в образцах — подсказки; в своих файлах их можно удалить.
