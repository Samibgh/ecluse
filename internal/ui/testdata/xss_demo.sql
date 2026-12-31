-- name: xss_demo
-- description: <script>alert(1)</script>
-- roles: [consumer]
SELECT '<img src=x onerror=alert(2)>' AS evil;
