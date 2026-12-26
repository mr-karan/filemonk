package jobs

import (
	"github.com/mr-karan/filemonk/internal/service"
)

func NewWebhookDeliveryJob(webhooks *service.WebhookService) Job {
	return Job{
		ID:          "webhook_delivery",
		Description: "Sends file and folder changes to webhooks",
		Schedule:    "0 */1 * * * *",
		Run:         webhooks.Deliver,
	}
}

func NewWebhookCleanupJob(webhooks *service.WebhookService) Job {
	return Job{
		ID:          "webhook_cleanup",
		Description: "Removes webhook history older than 30 days",
		Schedule:    "0 0 3 * * *",
		Run:         webhooks.Cleanup,
	}
}
