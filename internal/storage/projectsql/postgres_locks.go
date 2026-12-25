package projectsql

// Fixed PostgreSQL advisory lock keys for both cluster and collaboration storage.
// Keep these allocations stable across processes and versions. Project-scoped
// locks use negative bigint hashes. Ingress and worker capacity use the
// two-integer lock space with distinct first keys.
const (
	PostgresClusterSchemaLock       int64 = 817263019
	PostgresClusterPolicyLock       int64 = 817263020
	postgresMaintenanceLock         int64 = 817263021
	PostgresParentObserverLock      int64 = 817263022
	PostgresLifecycleSchemaLock     int64 = 817263023
	PostgresIngressNamespace              = 817263024
	PostgresWorkerCapacityNamespace       = 817263025
)
