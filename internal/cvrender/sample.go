package cvrender

// SampleDocument returns a fictional CV with the same shape as a typical reference CV (six
// roles, seven skill rows). It holds no real personal data. It backs the golden test and the
// cveditor warm-up, which fills the tectonic cache at image build time.
func SampleDocument() Document {
	return Document{
		Name:      "Alex Example",
		TitleLine: "Senior Backend Engineer",
		Location:  "Lisbon, Portugal (UTC+0) · Remote",
		Phone:     "+1 555 0100",
		Email:     "alex@example.com",
		LinkedIn:  "alex-example",
		Summary:   "Senior Backend Engineer with 10+ years of experience building Go and Kotlin services for logistics, payments, and e-commerce products. Strong background in API design, data modeling, high-throughput messaging, and running services in production on AWS and Kubernetes.",
		Experience: []Experience{
			{
				Title: "Senior Backend Engineer, Platform team", Company: "Parcelwise Ltd.", CompanyTagline: "Logistics SaaS for delivery fleets",
				Location: "Remote", Dates: "Mar 2023 – Present",
				Bullets: []string{
					"Build Go services for shipment tracking and route planning on Kafka, PostgreSQL, and Redis, handling 25k tracking events per second at peak.",
					"Rewrote the nightly route-optimization batch as a streaming pipeline, cutting time-to-plan for large fleets from 40 to 6 minutes.",
					"Designed the public REST and webhook API used by 300+ carrier integrations, with versioning, rate limits, and idempotency keys.",
					"Lead the team's on-call rotation and introduced SLOs, error budgets, and blameless postmortems.",
				},
			},
			{
				Title: "Backend Engineer, Payments Core", Company: "Ledgerly Payments S.A.", CompanyTagline: "Card and payouts processing",
				Location: "Lisbon, Portugal", Dates: "Jun 2020 – Feb 2023",
				Bullets: []string{
					"Developed Kotlin and Go microservices for card authorization and merchant payouts, keeping the payouts API at 99.99% availability.",
					"Built a double-entry ledger and an automated reconciliation job that reduced manual reconciliation work by 70%.",
					"Migrated service-to-service traffic from REST to gRPC with mTLS, and moved deployments to Kubernetes with Helm and Argo CD.",
				},
			},
			{
				Title: "Backend Engineer", Company: "Bazaro", CompanyTagline: "Online marketplace for second-hand goods",
				Location: "Lisbon, Portugal", Dates: "Sep 2018 – May 2020",
				Bullets: []string{
					"Reworked listing search on Elasticsearch, lowering p99 search latency from 800 ms to 150 ms.",
					"Built the checkout and order-state services in Kotlin with Spring Boot, PostgreSQL, and RabbitMQ.",
					"Added contract tests and a staging environment per pull request, which halved checkout-related incidents.",
				},
			},
			{
				Title: "Software Engineer, Game Backend", Company: "Pixel Harbor Games", CompanyTagline: "Mobile game studio",
				Location: "Porto, Portugal", Dates: "Jul 2016 – Aug 2018",
				Bullets: []string{
					"Built matchmaking and leaderboard services in Java and Redis for titles with 2M daily active players.",
					"Introduced load testing before live events and autoscaling on AWS, removing launch-day outages.",
					"Maintained the in-game store backend and its integration with app store purchase receipts.",
				},
			},
			{
				Title: "Java Developer", Company: "Northwind Consulting", CompanyTagline: "Software consultancy",
				Location: "Porto, Portugal", Dates: "Oct 2014 – Jun 2016",
				Bullets: []string{
					"Delivered Java backends for retail and insurance clients, from requirements workshops to production releases, and maintained their Oracle and PostgreSQL databases.",
				},
			},
			{
				Title: "Software Engineering Intern", Company: "Example Technical University",
				Location: "Porto, Portugal", Dates: "Feb 2014 – Sep 2014",
				Bullets: []string{
					"Built an internal room-booking web application in Java with a PostgreSQL database, automated its tests, and handed it over to the university IT team.",
				},
			},
		},
		Skills: []SkillGroup{
			{Category: "Languages", Items: []string{"Go (Golang)", "Kotlin", "Java", "SQL"}},
			{Category: "Backend", Items: []string{"Microservices", "REST", "gRPC", "Spring Boot", "API design"}},
			{Category: "Data", Items: []string{"PostgreSQL", "Redis", "Elasticsearch", "DynamoDB"}},
			{Category: "Messaging", Items: []string{"Kafka", "RabbitMQ", "AWS SQS"}},
			{Category: "Infrastructure", Items: []string{"AWS", "Kubernetes", "Docker", "Terraform", "Helm", "Argo CD"}},
			{Category: "Observability", Items: []string{"OpenTelemetry", "Prometheus", "Grafana"}},
			{Category: "Practices", Items: []string{"Domain-driven design", "TDD", "SLOs", "code review"}},
		},
		Education: []Education{
			{Institution: "Example Technical University", Degree: "M.Sc. in Computer Engineering"},
		},
	}
}
