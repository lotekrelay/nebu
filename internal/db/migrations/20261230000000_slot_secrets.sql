-- Create "slot_secrets" table
CREATE TABLE `slot_secrets` (
  `slot_id` text NOT NULL,
  `name` text NOT NULL,
  `ciphertext` text NOT NULL,
  `updated_at` text NOT NULL,
  PRIMARY KEY (`slot_id`, `name`),
  CONSTRAINT `0` FOREIGN KEY (`slot_id`) REFERENCES `slots` (`id`) ON UPDATE NO ACTION ON DELETE CASCADE
);
