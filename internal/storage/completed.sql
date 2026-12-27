SELECT j.origin, j.flavor, j.pkgname, j.result, j.detail, j.elapsed,
       coalesce(dep.pkgname, ''), j.impact
  FROM jobs j
  LEFT JOIN jobs dep ON dep.id = j.blocked_by
 WHERE j.build_id = ? AND j.result <> 'queued'
 ORDER BY j.ordinal
