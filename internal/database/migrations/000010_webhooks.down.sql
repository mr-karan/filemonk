DELETE FROM rbac_permissions WHERE slug = 'webhook.manage';
DROP TABLE webhook_deliveries;
DROP TABLE file_events;
DROP TABLE webhook_endpoints;
