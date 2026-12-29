-- +goose Up
update battle set status='open' where status='frozen';
