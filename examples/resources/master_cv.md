<!--
  ПРИМЕР master CV. Все люди, компании и цифры вымышлены.

  Это единственный источник фактов о вашем опыте: CV-редактор (Claude) берёт отсюда
  работодателей, должности, даты, технологии и цифры и НИЧЕГО не придумывает сверх этого.
  Поэтому пишите подробно: всё, что здесь есть, может попасть в резюме; чего здесь нет —
  не попадёт никогда.

  Скопируйте в resources/private/master_cv.md (папка в .gitignore) и замените своими данными.
  Формат свободный (Markdown). Полезно:
  - у каждой роли: компания (с юр. суффиксом, если нужен), чем занимается, должность,
    формат (Remote / город), даты "Mon YYYY – Mon YYYY" или "Mon YYYY – Present";
  - буллеты с технологиями и реальными результатами (только цифры, которые можно показывать);
  - строка "Technologies:" у роли — технология из неё может попасть в буллеты этой роли;
  - заметки об использовании ("never mention X in a CV", NDA) — редактор их соблюдает,
    при конфликте побеждает более новая датированная заметка.
-->

# Master CV

## Contact

- Alex Example, Senior Backend Engineer
- Lisbon, Portugal (UTC+0), remote
- +1 555 0100
- alex@example.com
- linkedin.com/in/alex-example
- github.com/alex-example (do not use in CVs)

## Summary

Senior Backend Engineer with 10+ years in production: Go and Kotlin services for logistics,
payments and e-commerce, API design, high-throughput messaging, AWS and Kubernetes.

## Experience

### Parcelwise Ltd. — Logistics SaaS for delivery fleets

Senior Backend Engineer, Platform team, Remote, Mar 2023 – Present

- Build Go services for shipment tracking and route planning on Kafka, PostgreSQL and Redis;
  the tracking pipeline handles 25k events per second at peak.
- Rewrote the nightly route-optimization batch as a streaming pipeline, cutting time-to-plan
  for large fleets from 40 to 6 minutes.
- Designed the public REST and webhook API used by 300+ carrier integrations: versioning,
  rate limits, idempotency keys.
- Lead the team's on-call rotation; introduced SLOs, error budgets and blameless postmortems.
- Technologies: Go, Kafka, PostgreSQL, Redis, AWS (EKS, SQS, DynamoDB), Kubernetes, Terraform,
  OpenTelemetry.

Note: never name Parcelwise customers in a CV (contractual).

### Ledgerly Payments S.A. — Card and payouts processing

Backend Engineer, Payments Core team, Lisbon, Portugal (hybrid), Jun 2020 – Feb 2023

- Developed Kotlin and Go microservices for card authorization and merchant payouts; kept the
  payouts API at 99.99% availability.
- Built a double-entry ledger and an automated reconciliation job that reduced manual
  reconciliation work by 70%.
- Migrated service-to-service traffic from REST to gRPC with mTLS; moved deployments to
  Kubernetes with Helm and Argo CD.
- Technologies: Kotlin, Go, PostgreSQL, Kafka, gRPC, Kubernetes, Helm, Argo CD, AWS.

### Bazaro — Online marketplace for second-hand goods

Backend Engineer, Lisbon, Portugal, Sep 2018 – May 2020

- Reworked listing search on Elasticsearch, lowering p99 search latency from 800 ms to 150 ms.
- Built the checkout and order-state services in Kotlin with Spring Boot, PostgreSQL and RabbitMQ.
- Added contract tests and a staging environment per pull request; checkout-related incidents
  halved.
- Technologies: Kotlin, Spring Boot, PostgreSQL, Elasticsearch, RabbitMQ, Docker.

### Pixel Harbor Games — Mobile game studio

Software Engineer, Game Backend, Porto, Portugal, Jul 2016 – Aug 2018

- Built matchmaking and leaderboard services in Java and Redis for titles with 2M daily active
  players.
- Introduced load testing before live events and autoscaling on AWS; no launch-day outages after.
- Maintained the in-game store backend and its app store receipt validation.
- Technologies: Java, Redis, MySQL, AWS (EC2, ELB), Jenkins.

### Northwind Consulting — Software consultancy

Java Developer, Porto, Portugal, Oct 2014 – Jun 2016

- Delivered Java backends for retail and insurance clients, from requirements workshops to
  production releases; maintained their Oracle and PostgreSQL databases.
- Technologies: Java, Spring, Oracle, PostgreSQL, Jenkins.

### Example Technical University — IT services

Software Engineering Intern, Porto, Portugal, Feb 2014 – Sep 2014

- Built an internal room-booking web application in Java with PostgreSQL, automated its tests
  and handed it over to the university IT team.

## Skills

- **Languages:** Go, Kotlin, Java, SQL, Python (scripting only, never in a CV)
- **Spoken languages:** English C1, Spanish B2, Portuguese native
- **Backend:** microservices, REST, gRPC, Spring Boot, API design, webhooks, idempotency
- **Data & messaging:** PostgreSQL, Redis, Elasticsearch, DynamoDB, MySQL, Kafka, RabbitMQ,
  AWS SQS
- **Infrastructure:** AWS, Kubernetes, Docker, Terraform, Helm, Argo CD, GitHub Actions, Jenkins
- **Observability:** OpenTelemetry, Prometheus, Grafana
- **Practices:** domain-driven design, TDD, SLOs and error budgets, code review, mentoring

## Education

Example Technical University — M.Sc. in Computer Engineering, 2009 – 2014
