-- +goose Up

-- Enforce RLS for table owners as well on dashboards extension tables (MR-D2).

ALTER TABLE ext_dashboards_dashboards FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_dashboards_placements FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_dashboards_widgets FORCE ROW LEVEL SECURITY;

-- +goose Down

ALTER TABLE ext_dashboards_widgets NO FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_dashboards_placements NO FORCE ROW LEVEL SECURITY;
ALTER TABLE ext_dashboards_dashboards NO FORCE ROW LEVEL SECURITY;
